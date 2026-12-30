// Package nginx detects how nginx is deployed (host process or docker
// container) and controls its upstream config files and reload.
//
// Development notes:
//   - Upstream files are owned per service; only the lines between the
//     dockroll:begin/end server markers belong to dockroll. Never rewrite the
//     rest of the file: user directives (keepalive, extra servers, comments)
//     must survive every deploy byte for byte.
//   - Missing upstream blocks or markers are inserted layer by layer; any
//     malformed or duplicate marker is an error, not something to paper over.
//   - Address scheme depends on the mode: host mode publishes on
//     127.0.0.1:<port_pool>, managed mode addresses the container IP on the
//     dockroll network.
package nginx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/docker"
)

type AddressKind string

const (
	AddressHostPort AddressKind = "hostport" // upstream points at 127.0.0.1:<pool port>
	AddressNetwork  AddressKind = "network"  // upstream points at <container ip>:<port> on nginx's network
)

type Manager struct {
	dk            *docker.Client
	mode          string // host | docker
	container     string // container name/ID selector (resolved dynamically on every call)
	containerID   string // last resolved container id
	kind          AddressKind
	network       string
	upstreamDir   string
	upstreamDirFn func() string
	mirrorDirFn   func() string
	reloadCmd     string
	validateCmd   string

	mu sync.Mutex // global nginx transaction lock (config writes + reloads)
}

type Server struct {
	Addr        string
	Weight      int
	MaxFails    int
	FailTimeout int
}

func (m *Manager) Mode() string      { return m.mode }
func (m *Manager) Kind() AddressKind { return m.kind }
func (m *Manager) Network() string   { return m.network }
func (m *Manager) UpstreamDir() string {
	if m.upstreamDirFn != nil {
		if d := m.upstreamDirFn(); d != "" {
			return d
		}
	}
	return m.upstreamDir
}

// SetUpstreamDirFunc makes the upstream directory dynamic: in managed mode it
// resolves to the active nginx config directory's upstreams folder.
func (m *Manager) SetUpstreamDirFunc(fn func() string) { m.upstreamDirFn = fn }

// SetUpstreamMirrorDirFunc mirrors every upstream write into a second
// directory. Host mode uses this to keep the active working directory's
// upstreams in sync with /etc/nginx/upstreams, so a later config revert does
// not bring back stale server lists.
func (m *Manager) SetUpstreamMirrorDirFunc(fn func() string) { m.mirrorDirFn = fn }
func (m *Manager) ContainerID() string                       { return m.containerID }

// WithLock runs fn under the global nginx transaction lock. Config writes and
// reloads (upstreams, site releases, image swaps) must share this lock so two
// writers never interleave their file change and reload.
func (m *Manager) WithLock(fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fn()
}

// resolveContainer finds the nginx container on every call instead of trusting
// a startup-cached id: recreating or upgrading the nginx container keeps the
// daemon working without a restart.
func (m *Manager) resolveContainer(ctx context.Context) (string, error) {
	list, err := m.dk.ContainerList(ctx, false, nil)
	if err != nil {
		return "", fmt.Errorf("list containers: %w", err)
	}
	var cands []docker.ContainerSummary
	for _, c := range list {
		if m.container != "" {
			if containerMatches(c, m.container) {
				cands = append(cands, c)
			}
			continue
		}
		if strings.Contains(strings.ToLower(c.Image), "nginx") {
			cands = append(cands, c)
		}
	}
	switch len(cands) {
	case 0:
		if m.container != "" {
			return "", fmt.Errorf("nginx container %q is not running", m.container)
		}
		return "", errors.New("no running nginx container found")
	case 1:
		m.containerID = cands[0].ID
		return cands[0].ID, nil
	default:
		for _, c := range cands {
			if c.ID == m.containerID {
				return c.ID, nil
			}
		}
		return "", fmt.Errorf("multiple nginx containers found [%s]; set nginx.container to pick one", candNames(cands))
	}
}

func containerNameOf(c docker.ContainerSummary) string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	if len(c.ID) > 12 {
		return c.ID[:12]
	}
	return c.ID
}

// New detects nginx deployment mode (unless explicitly configured) and
// derives the upstream address scheme and reload strategy from it.
func New(ctx context.Context, nc config.Nginx, dk *docker.Client) (*Manager, error) {
	mode := strings.ToLower(strings.TrimSpace(nc.Mode))
	if mode == "" {
		mode = "auto"
	}
	hostAlive := hostNginxAlive()

	running, listErr := dk.ContainerList(ctx, false, nil)
	if listErr != nil && mode != "host" {
		return nil, fmt.Errorf("list containers: %w", listErr)
	}
	var cands []docker.ContainerSummary
	for _, c := range running {
		if nc.Container != "" {
			if containerMatches(c, nc.Container) {
				cands = append(cands, c)
			}
			continue
		}
		if strings.Contains(strings.ToLower(c.Image), "nginx") {
			cands = append(cands, c)
		}
	}

	switch mode {
	case "host":
		if !hostAlive {
			return nil, errors.New("nginx.mode=host but no host nginx process was detected (neither /run/nginx.pid nor the systemd unit is active)")
		}
	case "docker":
		// Internal only: set by EnsureManaged for the dockroll-managed
		// container. External nginx containers are not adopted or managed.
		if len(cands) == 0 {
			if nc.Container != "" {
				return nil, fmt.Errorf("managed nginx container %q is not running", nc.Container)
			}
			return nil, errors.New("managed nginx container is not running")
		}
		if len(cands) > 1 {
			return nil, fmt.Errorf("multiple nginx containers found [%s]; set nginx.container to pick one", candNames(cands))
		}
	case "auto":
		switch {
		case hostAlive:
			mode = "host"
		case len(cands) > 0:
			return nil, fmt.Errorf("found nginx container(s) [%s] but external nginx containers are not supported; "+
				"use nginx.mode: managed to let dockroll run its own nginx", candNames(cands))
		default:
			return nil, errors.New("no host nginx detected; use nginx.mode: managed to let dockroll run its own nginx")
		}
	default:
		return nil, fmt.Errorf("unknown nginx.mode %q (want auto|host|managed)", nc.Mode)
	}

	upstreamDir := "/etc/nginx/upstreams"
	if mode != "host" {
		upstreamDir = filepath.Join(nc.RootDir, "upstreams")
	}
	m := &Manager{dk: dk, mode: mode, container: strings.TrimSpace(nc.Container), upstreamDir: upstreamDir, reloadCmd: nc.ReloadCommand, validateCmd: nc.ValidateCommand}
	if mode == "host" {
		m.kind = AddressHostPort
		return m, nil
	}

	cid := cands[0].ID
	ins, err := dk.ContainerInspect(ctx, cid)
	if err != nil {
		return nil, fmt.Errorf("inspect nginx container: %w", err)
	}
	m.containerID = cid
	if m.container == "" {
		// Remember the resolved name so a recreated container with the same
		// name is still found, while unrelated nginx containers added later
		// do not make the selection ambiguous.
		m.container = containerNameOf(cands[0])
	}
	if ins.HostConfig.NetworkMode == "host" {
		m.kind = AddressHostPort
		return m, nil
	}

	var nets []string
	for n := range ins.NetworkSettings.Networks {
		if n == "host" || n == "none" {
			continue
		}
		nets = append(nets, n)
	}
	if len(nets) == 1 && nets[0] == "host" {
		m.kind = AddressHostPort
		return m, nil
	}
	if nc.Network != "" {
		if !contains(nets, nc.Network) {
			return nil, fmt.Errorf("nginx container is not attached to network %q (attached: %s)", nc.Network, strings.Join(nets, ", "))
		}
		m.kind = AddressNetwork
		m.network = nc.Network
		return m, nil
	}
	// Prefer a user-defined network over the default bridge when several exist.
	candsNets := nets
	if len(nets) > 1 {
		var filtered []string
		for _, n := range nets {
			if n != "bridge" {
				filtered = append(filtered, n)
			}
		}
		candsNets = filtered
	}
	switch len(candsNets) {
	case 0:
		return nil, fmt.Errorf("nginx container has no usable network (attached: %s); set nginx.network", strings.Join(nets, ", "))
	case 1:
		m.kind = AddressNetwork
		m.network = candsNets[0]
		return m, nil
	default:
		return nil, fmt.Errorf("nginx container is attached to multiple networks [%s]; set nginx.network to pick one", strings.Join(nets, ", "))
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func candNames(c []docker.ContainerSummary) string {
	var names []string
	for _, x := range c {
		n := strings.TrimPrefix(strings.Join(x.Names, ","), "/")
		if n == "" {
			n = x.ID[:12]
		}
		names = append(names, n+"("+x.Image+")")
	}
	return strings.Join(names, ", ")
}

func containerMatches(c docker.ContainerSummary, want string) bool {
	want = strings.TrimPrefix(strings.TrimSpace(want), "/")
	if strings.HasPrefix(c.ID, want) && want != "" {
		return true
	}
	for _, n := range c.Names {
		if strings.TrimPrefix(n, "/") == want {
			return true
		}
	}
	return false
}

// hostNginxAlive checks for a nginx process running on the host (not in a
// container): a live pid from the pid file, or an active systemd unit.
func hostNginxAlive() bool {
	for _, p := range []string{"/run/nginx.pid", "/var/run/nginx.pid"} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			continue
		}
		if syscall.Kill(pid, 0) != nil {
			continue
		}
		// Guard against pid reuse on Linux.
		if comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
			if !strings.Contains(strings.ToLower(string(comm)), "nginx") {
				continue
			}
		}
		return true
	}
	if _, err := exec.LookPath("nginx"); err == nil {
		if exec.Command("systemctl", "is-active", "--quiet", "nginx").Run() == nil {
			return true
		}
	}
	return false
}

func runShell(ctx context.Context, cmd string) error {
	out, err := exec.CommandContext(ctx, "sh", "-c", cmd).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", cmd, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *Manager) Validate(ctx context.Context) error {
	if m.validateCmd != "" {
		return runShell(ctx, m.validateCmd)
	}
	switch m.mode {
	case "host":
		out, err := exec.CommandContext(ctx, "nginx", "-t").CombinedOutput()
		if err != nil {
			return fmt.Errorf("nginx -t: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		cid, err := m.resolveContainer(ctx)
		if err != nil {
			return err
		}
		code, out, err := m.dk.Exec(ctx, cid, []string{"nginx", "-t"})
		if err != nil {
			return fmt.Errorf("nginx -t (container): %w", err)
		}
		if code != 0 {
			return fmt.Errorf("nginx -t (container): exit %d: %s", code, strings.TrimSpace(out))
		}
		return nil
	}
}

// Reload validates the config and makes nginx pick it up without dropping
// established connections.
func (m *Manager) Reload(ctx context.Context) error {
	if err := m.Validate(ctx); err != nil {
		return err
	}
	switch m.mode {
	case "host":
		if m.reloadCmd != "" {
			return runShell(ctx, m.reloadCmd)
		}
		var firstErr string
		if p, err := exec.LookPath("systemctl"); err == nil {
			if out, err := exec.CommandContext(ctx, p, "reload", "nginx").CombinedOutput(); err == nil {
				return nil
			} else {
				firstErr = strings.TrimSpace(string(out))
			}
		}
		if out, err := exec.CommandContext(ctx, "nginx", "-s", "reload").CombinedOutput(); err != nil {
			msg := strings.TrimSpace(string(out))
			if firstErr != "" {
				return fmt.Errorf("reload nginx: systemctl: %s; nginx -s reload: %v: %s", firstErr, err, msg)
			}
			return fmt.Errorf("reload nginx: %v: %s", err, msg)
		}
		return nil
	default:
		cid, err := m.resolveContainer(ctx)
		if err != nil {
			return err
		}
		// `nginx -s reload` works regardless of what runs as PID 1 in the
		// container, unlike sending SIGHUP to the container.
		code, out, err := m.dk.Exec(ctx, cid, []string{"nginx", "-s", "reload"})
		if err != nil {
			return fmt.Errorf("reload nginx container: %w", err)
		}
		if code != 0 {
			return fmt.Errorf("reload nginx container: exit %d: %s", code, strings.TrimSpace(out))
		}
		return nil
	}
}

// HasUpstreamInclude dumps the effective nginx config and checks whether the
// upstream dir is referenced. Best effort: used for a startup warning only.
func (m *Manager) HasUpstreamInclude(ctx context.Context) (bool, error) {
	needle := strings.TrimRight(m.UpstreamDir(), "/")
	switch m.mode {
	case "host":
		out, err := exec.CommandContext(ctx, "nginx", "-T").CombinedOutput()
		if err != nil && len(out) == 0 {
			return false, err
		}
		return strings.Contains(string(out), needle), nil
	default:
		cid, err := m.resolveContainer(ctx)
		if err != nil {
			return false, err
		}
		_, out, err := m.dk.Exec(ctx, cid, []string{"nginx", "-T"})
		if err != nil {
			return false, err
		}
		return strings.Contains(out, needle), nil
	}
}

// UpstreamName returns the nginx upstream block name for a service.
func UpstreamName(service string) string {
	return "dockroll_" + strings.ReplaceAll(service, "-", "_")
}

func (m *Manager) UpstreamPath(service string) string {
	return filepath.Join(m.UpstreamDir(), service+".conf")
}

// Markers delimiting the server lines dockroll owns inside an upstream block.
// Same idea as USER CODE BEGIN/END sections generated by STM32CubeMX: the tool
// only touches what is between its markers and leaves the rest of the file
// (upstream header, keepalive, user directives) alone.
const (
	markerBeginPrefix = "# dockroll:begin servers "
	markerEndPrefix   = "# dockroll:end servers "
	legacyHeader      = "# managed by dockroll, do not edit"
)

// fileHeader is written above the block only when the file is created from
// scratch (or migrated from the older whole-file format).
var fileHeader = []byte("# dockroll manages only the server lines between the begin/end markers;\n" +
	"# everything else in this file is yours and is preserved as-is.\n")

func (m *Manager) RenderUpstream(service string, servers []Server, keepalive int) []byte {
	name := UpstreamName(service)
	var b bytes.Buffer
	fmt.Fprintf(&b, "upstream %s {\n", name)
	fmt.Fprintf(&b, "    %s%s\n", markerBeginPrefix, name)
	b.Write(RenderServerLines(servers))
	fmt.Fprintf(&b, "    %s%s\n", markerEndPrefix, name)
	if keepalive > 0 {
		fmt.Fprintf(&b, "    keepalive %d;\n", keepalive)
	}
	b.WriteString("}\n")
	return b.Bytes()
}

// RenderUpstreamFile renders a complete new upstream file (dockroll header
// plus the upstream block), matching what WriteUpstream writes when creating a
// file from scratch.
func RenderUpstreamFile(service string, servers []Server, keepalive int) []byte {
	name := UpstreamName(service)
	var b bytes.Buffer
	b.Write(fileHeader)
	fmt.Fprintf(&b, "upstream %s {\n", name)
	fmt.Fprintf(&b, "    %s%s\n", markerBeginPrefix, name)
	b.Write(RenderServerLines(servers))
	fmt.Fprintf(&b, "    %s%s\n", markerEndPrefix, name)
	if keepalive > 0 {
		fmt.Fprintf(&b, "    keepalive %d;\n", keepalive)
	}
	b.WriteString("}\n")
	return b.Bytes()
}

// RenderServerLines renders only the server lines dockroll owns inside an
// upstream block (no markers, no upstream header).
func RenderServerLines(servers []Server) []byte {
	var b bytes.Buffer
	if len(servers) == 0 {
		// nginx rejects an upstream with no server entries ("no servers are
		// inside upstream"). Keep a disabled placeholder so a service that is
		// referenced in config but not deployed yet (or temporarily stopped)
		// still yields a valid config and answers 502 until a deploy adds the
		// real server.
		b.WriteString("    server 127.0.0.1:1 down;\n")
		return b.Bytes()
	}
	for _, s := range servers {
		fmt.Fprintf(&b, "    server %s", s.Addr)
		if s.Weight > 0 {
			fmt.Fprintf(&b, " weight=%d", s.Weight)
		}
		fmt.Fprintf(&b, " max_fails=%d fail_timeout=%ds;\n", s.MaxFails, s.FailTimeout)
	}
	return b.Bytes()
}

// upstreamDoc is an upstream file split around its dockroll-owned marker pair.
type upstreamDoc struct {
	before []byte // everything before the begin marker line
	begin  []byte // the begin marker line, newline included
	body   []byte // bytes between the marker lines (dockroll-owned servers)
	end    []byte // the end marker line, newline included
	after  []byte // everything after the end marker line
}

func (d upstreamDoc) bytes() []byte {
	out := make([]byte, 0, len(d.before)+len(d.begin)+len(d.body)+len(d.end)+len(d.after))
	out = append(out, d.before...)
	out = append(out, d.begin...)
	out = append(out, d.body...)
	out = append(out, d.end...)
	out = append(out, d.after...)
	return out
}

func upstreamHeader(line, name string) bool {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "upstream") {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(t, "upstream"))
	if rest == name+" {" || rest == name+"{" {
		return true
	}
	return false
}

func braceDelta(line string) int {
	if i := strings.IndexByte(line, '#'); i >= 0 {
		line = line[:i]
	}
	return strings.Count(line, "{") - strings.Count(line, "}")
}

func findUpstreamEnd(lines []string, header int, name string) (int, error) {
	depth := 0
	for i := header; i < len(lines); i++ {
		d := braceDelta(lines[i])
		if i == header {
			opens := strings.Count(lines[i], "{")
			closes := strings.Count(lines[i], "}")
			if opens == 0 {
				return -1, fmt.Errorf("malformed upstream %s: missing opening brace", name)
			}
			if opens > 0 && closes > 0 && opens == closes {
				return i, nil // compact single-line block, handled by caller
			}
		}
		depth += d
		if depth == 0 {
			return i, nil
		}
		if depth < 0 {
			return -1, fmt.Errorf("malformed upstream %s: unbalanced braces", name)
		}
	}
	return -1, fmt.Errorf("malformed upstream %s: missing closing brace", name)
}

func inlineBraces(line string) string {
	i := strings.IndexByte(line, '{')
	j := strings.LastIndexByte(line, '}')
	if i < 0 || j <= i {
		return ""
	}
	return line[i+1 : j]
}

// parseUpstreamDoc splits content around the dockroll marker pair of name.
// Missing pieces are created layer by layer: a missing upstream block is
// appended at the bottom of the file, missing markers are inserted at the top
// of the upstream block. Malformed or duplicate structures are rejected.
func parseUpstreamDoc(content []byte, name string) (upstreamDoc, error) {
	lines := strings.SplitAfter(string(content), "\n")
	header := -1
	for i, ln := range lines {
		if upstreamHeader(ln, name) {
			if header >= 0 {
				return upstreamDoc{}, fmt.Errorf("malformed upstream %s: multiple upstream blocks", name)
			}
			header = i
		}
	}
	if header < 0 {
		if len(content) > 0 && !bytes.HasSuffix(content, []byte("\n")) {
			content = append(append([]byte{}, content...), '\n')
		}
		content = append(append([]byte{}, content...), []byte("upstream "+name+" {\n}\n")...)
		lines = strings.SplitAfter(string(content), "\n")
		for i, ln := range lines {
			if upstreamHeader(ln, name) {
				header = i
				break
			}
		}
	}
	end, err := findUpstreamEnd(lines, header, name)
	if err != nil {
		return upstreamDoc{}, err
	}
	if end == header {
		if strings.TrimSpace(inlineBraces(lines[header])) != "" {
			return upstreamDoc{}, fmt.Errorf("malformed upstream %s: expected { and } on separate lines", name)
		}
		lines[header] = "upstream " + name + " {\n"
		newLines := make([]string, 0, len(lines)+1)
		newLines = append(newLines, lines[:header+1]...)
		newLines = append(newLines, "}\n")
		newLines = append(newLines, lines[header+1:]...)
		lines = newLines
		end = header + 1
	}
	begin, endMark := -1, -1
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		isB := t == markerBeginPrefix+name
		isE := t == markerEndPrefix+name
		if !isB && !isE {
			continue
		}
		if i <= header || i >= end {
			return upstreamDoc{}, fmt.Errorf("malformed upstream %s: marker outside upstream block", name)
		}
		if isB {
			if begin >= 0 || endMark >= 0 {
				return upstreamDoc{}, fmt.Errorf("malformed dockroll markers for %s: need exactly one begin before one end", name)
			}
			begin = i
		} else {
			if endMark >= 0 || begin < 0 {
				return upstreamDoc{}, fmt.Errorf("malformed dockroll markers for %s: need exactly one begin before one end", name)
			}
			endMark = i
		}
	}
	if begin < 0 && endMark < 0 {
		ins := []string{"    " + markerBeginPrefix + name + "\n", "    " + markerEndPrefix + name + "\n"}
		newLines := make([]string, 0, len(lines)+2)
		newLines = append(newLines, lines[:header+1]...)
		newLines = append(newLines, ins...)
		newLines = append(newLines, lines[header+1:]...)
		lines = newLines
		begin, endMark = header+1, header+2
	} else if begin < 0 || endMark < 0 {
		return upstreamDoc{}, fmt.Errorf("malformed dockroll markers for %s: need exactly one begin before one end", name)
	}
	join := func(parts []string) []byte { return []byte(strings.Join(parts, "")) }
	return upstreamDoc{
		before: join(lines[:begin]),
		begin:  []byte(lines[begin]),
		body:   join(lines[begin+1 : endMark]),
		end:    []byte(lines[endMark]),
		after:  join(lines[endMark+1:]),
	}, nil
}

// ApplySeed renders a complete upstream file from a seed template: everything
// outside the dockroll markers comes from the seed verbatim, the marker body
// is replaced with the rendered server lines. Missing upstream blocks or
// markers in the seed are created; malformed markers are rejected.
func ApplySeed(service string, seed []byte, servers []Server) ([]byte, error) {
	name := UpstreamName(service)
	doc, err := parseUpstreamDoc(seed, name)
	if err != nil {
		return nil, fmt.Errorf("upstream seed for %s: %w", service, err)
	}
	doc.body = RenderServerLines(servers)
	return doc.bytes(), nil
}

// spliceManaged replaces only the dockroll-owned block in an existing file,
// inserting a missing upstream block or missing markers when needed. Bytes
// outside the markers are kept verbatim.
func spliceManaged(existing []byte, name string, rendered []byte) ([]byte, error) {
	rp, err := parseUpstreamDoc(rendered, name)
	if err != nil {
		return nil, fmt.Errorf("internal: rendered upstream for %s: %w", name, err)
	}
	ep, err := parseUpstreamDoc(existing, name)
	if err != nil {
		return nil, err
	}
	ep.body = rp.body
	return ep.bytes(), nil
}

// WriteUpstream writes the rendered upstream. When the file does not exist it
// is created with markers; when it exists only the marked block is replaced
// (missing upstream block/markers are inserted as needed), leaving everything
// outside the markers verbatim. prev is the full previous file content so
// callers can restore it if the nginx reload fails.
func (m *Manager) WriteUpstream(service string, content []byte) (prev []byte, existed bool, changed bool, err error) {
	path := m.UpstreamPath(service)
	name := UpstreamName(service)
	var out []byte
	if b, e := os.ReadFile(path); e == nil {
		prev = b
		existed = true
		if bytes.HasPrefix(prev, []byte(legacyHeader)) {
			out = append(append([]byte{}, fileHeader...), content...)
		} else {
			merged, serr := spliceManaged(prev, name, content)
			if serr != nil {
				return prev, true, false, fmt.Errorf("upstream file %s: %w", path, serr)
			}
			if bytes.Equal(prev, merged) {
				return prev, true, false, nil
			}
			out = merged
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, false, false, e
	} else {
		out = append(append([]byte{}, fileHeader...), content...)
	}
	if err := os.MkdirAll(m.UpstreamDir(), 0o755); err != nil {
		return prev, existed, false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		_ = os.Remove(tmp)
		return prev, existed, false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return prev, existed, false, err
	}
	m.mirrorUpstream(path, out)
	return prev, existed, true, nil
}

// mirrorUpstream copies a just-written upstream file into the mirror dir when
// configured and different from path's dir (host mode active working dir).
func (m *Manager) mirrorUpstream(path string, content []byte) {
	if m.mirrorDirFn == nil {
		return
	}
	dir := m.mirrorDirFn()
	if dir == "" || filepath.Clean(dir) == filepath.Clean(filepath.Dir(path)) {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	dst := filepath.Join(dir, filepath.Base(path))
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
	}
}

func (m *Manager) RestoreUpstream(service string, prev []byte, existed bool) error {
	path := m.UpstreamPath(service)
	if !existed {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil {
			m.removeMirrored(path)
		}
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, prev, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	m.mirrorUpstream(path, prev)
	return nil
}

// removeMirrored deletes the mirror copy of an upstream file, keeping the
// active working directory in sync when a failed write is rolled back.
func (m *Manager) removeMirrored(path string) {
	if m.mirrorDirFn == nil {
		return
	}
	dir := m.mirrorDirFn()
	if dir == "" || filepath.Clean(dir) == filepath.Clean(filepath.Dir(path)) {
		return
	}
	_ = os.Remove(filepath.Join(dir, filepath.Base(path)))
}
