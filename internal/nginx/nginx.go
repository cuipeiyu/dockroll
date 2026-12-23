// Package nginx detects how nginx is deployed (host process or docker
// container) and controls its upstream config files and reload.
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
	"syscall"

	"github.com/cuipeiyu/dockworker/internal/config"
	"github.com/cuipeiyu/dockworker/internal/docker"
)

type AddressKind string

const (
	AddressHostPort AddressKind = "hostport" // upstream points at 127.0.0.1:<pool port>
	AddressNetwork  AddressKind = "network"  // upstream points at <container ip>:<port> on nginx's network
)

type Manager struct {
	dk          *docker.Client
	mode        string // host | docker
	containerID string
	kind        AddressKind
	network     string
	upstreamDir string
	reloadCmd   string
	validateCmd string
}

type Server struct {
	Addr        string
	Weight      int
	MaxFails    int
	FailTimeout int
}

func (m *Manager) Mode() string        { return m.mode }
func (m *Manager) Kind() AddressKind   { return m.kind }
func (m *Manager) Network() string     { return m.network }
func (m *Manager) UpstreamDir() string { return m.upstreamDir }
func (m *Manager) ContainerID() string { return m.containerID }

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
		if len(cands) == 0 {
			if nc.Container != "" {
				return nil, fmt.Errorf("nginx.mode=docker but no running container named %q was found", nc.Container)
			}
			return nil, errors.New("nginx.mode=docker but no running nginx container was found (set nginx.container)")
		}
		if len(cands) > 1 {
			return nil, fmt.Errorf("multiple nginx containers found [%s]; set nginx.container to pick one", candNames(cands))
		}
		mode = "docker"
	case "auto":
		switch {
		case len(cands) > 0 && hostAlive:
			return nil, fmt.Errorf("detected both host nginx and nginx container(s) [%s]; set nginx.mode explicitly (host or docker)", candNames(cands))
		case len(cands) > 1:
			return nil, fmt.Errorf("multiple nginx containers found [%s]; set nginx.container to pick one", candNames(cands))
		case len(cands) == 1:
			mode = "docker"
		case hostAlive:
			mode = "host"
		default:
			return nil, errors.New("no nginx detected: no host nginx process and no running nginx container (set nginx.mode / nginx.container explicitly)")
		}
	default:
		return nil, fmt.Errorf("unknown nginx.mode %q (want auto|host|docker)", nc.Mode)
	}

	m := &Manager{dk: dk, mode: mode, upstreamDir: nc.UpstreamDir, reloadCmd: nc.ReloadCommand, validateCmd: nc.ValidateCommand}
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
		code, out, err := m.dk.Exec(ctx, m.containerID, []string{"nginx", "-t"})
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
		if err := m.dk.ContainerKill(ctx, m.containerID, "SIGHUP"); err != nil {
			return fmt.Errorf("reload nginx container: %w", err)
		}
		return nil
	}
}

// HasUpstreamInclude dumps the effective nginx config and checks whether the
// upstream dir is referenced. Best effort: used for a startup warning only.
func (m *Manager) HasUpstreamInclude(ctx context.Context) (bool, error) {
	needle := strings.TrimRight(m.upstreamDir, "/")
	switch m.mode {
	case "host":
		out, err := exec.CommandContext(ctx, "nginx", "-T").CombinedOutput()
		if err != nil && len(out) == 0 {
			return false, err
		}
		return strings.Contains(string(out), needle), nil
	default:
		_, out, err := m.dk.Exec(ctx, m.containerID, []string{"nginx", "-T"})
		if err != nil {
			return false, err
		}
		return strings.Contains(out, needle), nil
	}
}

// UpstreamName returns the nginx upstream block name for a service.
func UpstreamName(service string) string {
	return "dockworker_" + strings.ReplaceAll(service, "-", "_")
}

func (m *Manager) UpstreamPath(service string) string {
	return filepath.Join(m.upstreamDir, service+".conf")
}

func (m *Manager) RenderUpstream(service string, servers []Server, keepalive int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# managed by dockworker, do not edit\nupstream %s {\n", UpstreamName(service))
	for _, s := range servers {
		fmt.Fprintf(&b, "    server %s", s.Addr)
		if s.Weight > 0 {
			fmt.Fprintf(&b, " weight=%d", s.Weight)
		}
		fmt.Fprintf(&b, " max_fails=%d fail_timeout=%ds;\n", s.MaxFails, s.FailTimeout)
	}
	if keepalive > 0 {
		fmt.Fprintf(&b, "    keepalive %d;\n", keepalive)
	}
	b.WriteString("}\n")
	return b.Bytes()
}

// WriteUpstream atomically replaces the service upstream file. It returns the
// previous content so callers can restore it if the nginx reload fails.
func (m *Manager) WriteUpstream(service string, content []byte) (prev []byte, existed bool, changed bool, err error) {
	path := m.UpstreamPath(service)
	if b, e := os.ReadFile(path); e == nil {
		prev = b
		existed = true
	}
	if existed && bytes.Equal(prev, content) {
		return prev, existed, false, nil
	}
	if err := os.MkdirAll(m.upstreamDir, 0o755); err != nil {
		return prev, existed, false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return prev, existed, false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return prev, existed, false, err
	}
	return prev, existed, true, nil
}

func (m *Manager) RestoreUpstream(service string, prev []byte, existed bool) error {
	path := m.UpstreamPath(service)
	if !existed {
		return os.Remove(path)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, prev, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
