// Package deployer orchestrates compose-based deployments. Two strategies
// share one pipeline:
//   - singleton (default): pull the image, replace one fixed compose project in
//     place, wait healthy, point the upstream at it; brief downtime.
//   - bluegreen: pull the image, start a new slot next to the old one, wait
//     healthy, weight traffic towards it for a canary window, cut over, then
//     tear down the old slot and prune the old image.
//
// Development notes:
//   - The service name does not come from the request: it is the primary
//     service resolved from the compose file (single service, or
//     x-dockroll.service when several).
//   - Upstream writes go through internal/nginx and touch only the server
//     lines between the dockroll markers; everything else stays byte for byte.
//   - Rollback here means the automatic failure path during a deploy/canary
//     window (restore the previous upstream/service record). There is no
//     user-facing rollback command: to go back, deploy the previous image tag.
//   - Rollout state (slot dirs, rendered compose, logs) lives under the data
//     dir; see the slot layout docs in README/AGENTS.
package deployer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cuipeiyu/dockroll/internal/compose"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/docker"
	"github.com/cuipeiyu/dockroll/internal/nginx"
	"github.com/cuipeiyu/dockroll/internal/store"
)

const (
	LabelService       = "dockroll.service"
	LabelPort          = "dockroll.port"
	LabelContainerPort = "dockroll.containerport"
	LabelSlot          = "dockroll.slot"
	LabelPrimary       = "dockroll.primary"
	LabelSpecHash      = "dockroll.spechash"
	LabelProjectDir    = "dockroll.projectdir"
)

var (
	serviceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	imageRefRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,255}$`)
	// ErrDraining is returned by Deploy while the daemon is waiting for
	// active deployments to finish before an upgrade restart.
	ErrDraining = errors.New("dockroll is restarting for an upgrade; retry shortly")
)

func ValidServiceName(s string) bool { return serviceNameRe.MatchString(s) }
func ValidImageRef(s string) bool    { return imageRefRe.MatchString(s) }

func deploymentSpecHash(src []byte, image, extraDigest string, addressKind nginx.AddressKind, network string) string {
	h := sha256.New()
	_, _ = h.Write(src)
	_, _ = h.Write([]byte("\n" + image + "\n" + extraDigest + "\n" + string(addressKind) + "\n" + network))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

type Deployer struct {
	cfg     *config.Config
	st      *store.Store
	dk      *docker.Client
	ng      *nginx.Manager
	log     *slog.Logger
	version string
	pool    []int

	svcLocks sync.Map // name -> *sync.Mutex

	activeMu sync.Mutex
	active   int  // deployments queued or running
	draining bool // API rejects new deployments (upgrade restart pending)

	canaryMu sync.Mutex
	canaryCh map[string]chan struct{} // closed when a job enters its canary window

	onDeployDone func() // called after a deployment job (including a background canary) ends

	allocMu  sync.Mutex
	reserved map[int]string

	httpc   *http.Client
	dataDir string // holds compose/ (stored sources) and slots/<name>-<slot>/ (rendered compose + logs)
}

// CheckCompose verifies that the docker compose CLI is available. env is the
// child process environment (DOCKER_HOST must point at the same daemon the
// HTTP client uses); nil inherits the current environment.
func CheckCompose(ctx context.Context, env []string) error {
	cmd := exec.CommandContext(ctx, "docker", "compose", "version")
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker compose CLI not available (install the Docker Compose plugin): %v: %s",
			err, strings.TrimSpace(string(out)))
	}
	return nil
}

func New(cfg *config.Config, st *store.Store, dk *docker.Client, ng *nginx.Manager, log *slog.Logger, version string) (*Deployer, error) {
	pool, err := config.ParsePortPool(cfg.PortPool)
	if err != nil {
		return nil, fmt.Errorf("port_pool: %w", err)
	}
	d := &Deployer{
		cfg:      cfg,
		st:       st,
		dk:       dk,
		ng:       ng,
		log:      log,
		version:  version,
		pool:     pool,
		reserved: map[int]string{},
		httpc:    &http.Client{Timeout: 2 * time.Second},
		dataDir:  filepath.Dir(cfg.DBPath),
	}
	for _, sub := range []string{"compose", "slots"} {
		if err := os.MkdirAll(filepath.Join(d.dataDir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	// Persist per-service overrides from config.yaml.
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !ValidServiceName(name) {
			return nil, fmt.Errorf("config: invalid service name %q", name)
		}
		sc := cfg.Services[name]
		if err := st.ApplyServiceConfig(name, store.ServiceConfig{
			ContainerPort: sc.ContainerPort,
			HealthPath:    sc.HealthPath,
			CanarySeconds: sc.CanarySeconds,
			WeightNew:     sc.WeightNew,
			WeightOld:     sc.WeightOld,
			StopTimeout:   sc.StopTimeout,
		}); err != nil {
			return nil, fmt.Errorf("apply config for service %q: %w", name, err)
		}
	}
	return d, nil
}

// SetOnDeployDone registers a callback invoked whenever a deployment job
// finishes (including a bluegreen canary that continued after the task queue
// was released). Used to prune bundles that a detached canary no longer needs.
func (d *Deployer) SetOnDeployDone(fn func()) { d.onDeployDone = fn }

func (d *Deployer) svcLock(name string) *sync.Mutex {
	v, _ := d.svcLocks.LoadOrStore(name, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func newJobID() string {
	b, err := randHex(8)
	if err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return b
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (d *Deployer) sourcePath(name string) string {
	return filepath.Join(d.dataDir, "compose", name+".yml")
}

func (d *Deployer) slotDir(name, slot string) string {
	return filepath.Join(d.dataDir, "slots", name+"-"+slot)
}

func (d *Deployer) slotFile(name, slot string) string {
	return filepath.Join(d.slotDir(name, slot), "docker-compose.yml")
}

// retireSlotDir removes the rendered compose file of a slot once its
// containers are gone, keeping the log files for troubleshooting; an empty
// directory is removed entirely.
func (d *Deployer) retireSlotDir(name, slot string) {
	dir := d.slotDir(name, slot)
	_ = os.Remove(d.slotFile(name, slot))
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func projectName(name, slot string) string {
	return "dockroll_" + name + "_" + slot
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// --- effective settings -----------------------------------------------------

func (d *Deployer) effHealthPath(s *store.Service, xd *compose.DockrollExt) string {
	if s.HealthPath != "" {
		return s.HealthPath
	}
	if xd != nil && xd.HealthPath != "" {
		return xd.HealthPath
	}
	return d.cfg.Defaults.HealthPath
}

func (d *Deployer) effCanary(s *store.Service, xd *compose.DockrollExt) int {
	if s.CanarySeconds > 0 {
		return s.CanarySeconds
	}
	if xd != nil && xd.CanarySeconds != nil {
		return *xd.CanarySeconds
	}
	return d.cfg.Defaults.CanarySeconds
}

func (d *Deployer) effWeightNew(s *store.Service, xd *compose.DockrollExt) int {
	if s.WeightNew > 0 {
		return s.WeightNew
	}
	if xd != nil && xd.WeightNew != nil && *xd.WeightNew > 0 {
		return *xd.WeightNew
	}
	return d.cfg.Defaults.WeightNew
}

func (d *Deployer) effWeightOld(s *store.Service, xd *compose.DockrollExt) int {
	if s.WeightOld > 0 {
		return s.WeightOld
	}
	if xd != nil && xd.WeightOld != nil && *xd.WeightOld > 0 {
		return *xd.WeightOld
	}
	return d.cfg.Defaults.WeightOld
}

func (d *Deployer) effStopTimeout(s *store.Service, xd *compose.DockrollExt) int {
	if s.StopTimeout > 0 {
		return s.StopTimeout
	}
	if xd != nil && xd.StopTimeout != nil && *xd.StopTimeout > 0 {
		return *xd.StopTimeout
	}
	return d.cfg.Defaults.StopTimeout
}

func (d *Deployer) effTargetPort(s *store.Service, xd *compose.DockrollExt, inferred int) int {
	if s.ContainerPort > 0 {
		return s.ContainerPort
	}
	if xd != nil && xd.Port != nil && *xd.Port > 0 {
		return *xd.Port
	}
	if inferred > 0 {
		return inferred
	}
	if d.cfg.Defaults.ContainerPort > 0 {
		return d.cfg.Defaults.ContainerPort
	}
	return 0
}

// --- container helpers ------------------------------------------------------

type containerRef struct {
	id            string
	running       bool
	primary       bool
	imageID       string
	containerPort int
	hostPort      int
	endpoint      string
	slot          string
	specHash      string
	projectDir    string
}

func (d *Deployer) inspectRef(ctx context.Context, id string) (*containerRef, error) {
	ins, err := d.dk.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	labels := ins.Config.Labels
	ref := &containerRef{
		id:         ins.ID,
		running:    ins.State.Running,
		primary:    labels[LabelPrimary] == "true",
		imageID:    ins.Image,
		slot:       labels[LabelSlot],
		specHash:   labels[LabelSpecHash],
		projectDir: labels[LabelProjectDir],
	}
	if p, err := strconv.Atoi(labels[LabelContainerPort]); err == nil && p > 0 {
		ref.containerPort = p
	}
	if d.ng.Kind() == nginx.AddressNetwork {
		if nw, ok := ins.NetworkSettings.Networks[d.ng.Network()]; ok && nw.IPAddress != "" && ref.containerPort > 0 {
			ref.endpoint = net.JoinHostPort(nw.IPAddress, strconv.Itoa(ref.containerPort))
		}
	} else {
		port := 0
		if p, err := strconv.Atoi(labels[LabelPort]); err == nil && p > 0 {
			port = p
		}
		if port == 0 && ref.containerPort > 0 {
			// Fallback read of the port binding.
			for _, b := range ins.NetworkSettings.Ports[fmt.Sprintf("%d/tcp", ref.containerPort)] {
				if p, err := strconv.Atoi(b.HostPort); err == nil && p > 0 {
					port = p
					break
				}
			}
		}
		if port > 0 {
			ref.hostPort = port
			ref.endpoint = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		}
	}
	return ref, nil
}

func (d *Deployer) mkServer(addr string, weight int) nginx.Server {
	return nginx.Server{
		Addr:        addr,
		Weight:      weight,
		MaxFails:    d.cfg.Defaults.MaxFails,
		FailTimeout: d.cfg.Defaults.FailTimeout,
	}
}

// --- ports ------------------------------------------------------------------

// allocPort picks a free port from the configured port_pool (default 30000-50000).
// A random starting offset is scanned so consecutive deploys spread over the pool.
func (d *Deployer) allocPort(ctx context.Context, service string) (int, error) {
	d.allocMu.Lock()
	defer d.allocMu.Unlock()
	used := map[int]bool{}
	for p := range d.reserved {
		used[p] = true
	}
	if cs, err := d.dk.ContainerList(ctx, true, nil); err == nil {
		for _, c := range cs {
			for _, pb := range c.Ports {
				if pb.PublicPort > 0 {
					used[pb.PublicPort] = true
				}
			}
		}
	}
	if svcs, err := d.st.ListServices(); err == nil {
		for _, s := range svcs {
			if s.CurrentPort > 0 {
				used[s.CurrentPort] = true
			}
		}
	}
	n := len(d.pool)
	start := randv2.IntN(n)
	for i := 0; i < n; i++ {
		p := d.pool[(start+i)%n]
		if used[p] {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			continue
		}
		_ = ln.Close()
		d.reserved[p] = service
		return p, nil
	}
	return 0, fmt.Errorf("no free port in port_pool %s", d.cfg.PortPool)
}

func (d *Deployer) releasePort(p int) {
	if p <= 0 {
		return
	}
	d.allocMu.Lock()
	delete(d.reserved, p)
	d.allocMu.Unlock()
}

// --- compose CLI ------------------------------------------------------------

func shellJoin(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		switch {
		case a == "":
			parts[i] = "''"
		case strings.ContainsAny(a, " \t\n'\"\\$&|;<>()*?[]{}#~`!"):
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		default:
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

func (d *Deployer) runCompose(ctx context.Context, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	jl := jobLogFrom(ctx)
	jl.op("$ docker compose %s", shellJoin(args))
	cmd := exec.CommandContext(cctx, "docker", append([]string{"compose"}, args...)...)
	if d.dk != nil {
		cmd.Env = d.dk.WithHost()
	}
	out, err := cmd.CombinedOutput()
	full := strings.TrimRight(string(out), "\r\n")
	msg := strings.TrimSpace(full)
	if len(msg) > 600 {
		msg = msg[:600] + "..."
	}
	if full != "" {
		jl.block("output", full)
	}
	if err != nil {
		jl.op("command failed: %v", err)
		return msg, fmt.Errorf("docker compose %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return msg, nil
}

// findPrimary locates the running primary container of a slot.
func (d *Deployer) findPrimary(ctx context.Context, name, slot string) (*containerRef, error) {
	cs, err := d.dk.ContainerList(ctx, true, []string{
		LabelService + "=" + name,
		LabelSlot + "=" + slot,
		LabelPrimary + "=true",
	})
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		if c.State != "running" || c.Labels["com.docker.compose.oneoff"] == "True" {
			continue
		}
		ref, err := d.inspectRef(ctx, c.ID)
		if err == nil && ref.running && ref.endpoint != "" {
			return ref, nil
		}
	}
	return nil, fmt.Errorf("primary container for slot %s not found", slot)
}

// teardownSlot stops and removes every container of a slot, preferring
// `docker compose down` and falling back to direct container removal.
func (d *Deployer) teardownSlot(ctx context.Context, name, slot, projectDir string, timeout int) {
	if slot == "" {
		return
	}
	project := projectName(name, slot)
	file := d.slotFile(name, slot)
	opLog(ctx, "teardown slot %s (project %s)", slot, project)
	dctx, cancel := context.WithTimeout(ctx, time.Duration(timeout+30)*time.Second)
	defer cancel()
	if _, err := os.Stat(file); err == nil {
		if projectDir == "" {
			projectDir = filepath.Join(d.dataDir, "compose")
		}
		args := []string{"-p", project, "-f", file, "--project-directory", projectDir, "down", "--remove-orphans"}
		if timeout > 0 {
			args = append(args, "-t", strconv.Itoa(timeout))
		}
		if _, err := d.runCompose(dctx, args...); err == nil {
			d.retireSlotDir(name, slot)
			return
		} else {
			d.log.Warn("compose down failed, falling back to container removal", "service", name, "slot", slot, "err", err)
			opLog(ctx, "compose down failed: %v; falling back to container removal", err)
		}
	}
	if cs, err := d.dk.ContainerList(dctx, true, []string{LabelService + "=" + name, LabelSlot + "=" + slot}); err == nil {
		for _, c := range cs {
			opLog(ctx, "remove container %s (state=%s)", shortID(c.ID), c.State)
			if c.State == "running" {
				_ = d.dk.ContainerStop(dctx, c.ID, timeout)
			}
			_ = d.dk.ContainerRemove(dctx, c.ID, true)
		}
	}
	d.retireSlotDir(name, slot)
}

// --- health -----------------------------------------------------------------

func (d *Deployer) healthOnce(ctx context.Context, endpoint, path string) error {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	url := "http://" + endpoint + path
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		opLog(ctx, "GET %s -> %v", url, err)
		return err
	}
	resp, err := d.httpc.Do(req)
	if err != nil {
		opLog(ctx, "GET %s -> error: %v (%s)", url, err, time.Since(start).Round(time.Millisecond))
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	opLog(ctx, "GET %s -> %d (%s)", url, resp.StatusCode, time.Since(start).Round(time.Millisecond))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return nil
}

func (d *Deployer) waitHealthy(ctx context.Context, endpoint, path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		last = d.healthOnce(ctx, endpoint, path)
		if last == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("health check timeout after %s: %w", timeout, last)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// --- deploy -----------------------------------------------------------------

func (d *Deployer) Deploy(name, image, composeYAML, workdir string) (jobID string, busy bool, err error) {
	if !ValidServiceName(name) {
		return "", false, fmt.Errorf("invalid service name %q", name)
	}
	if image != "" && !ValidImageRef(image) {
		return "", false, fmt.Errorf("invalid image reference %q", image)
	}
	composeYAML = strings.TrimSpace(composeYAML)
	if composeYAML == "" && image == "" {
		return "", false, fmt.Errorf("image is required when compose is not provided")
	}
	if workdir != "" {
		if !filepath.IsAbs(workdir) {
			return "", false, fmt.Errorf("workdir must be an absolute path")
		}
		workdir = filepath.Clean(workdir)
	}
	if composeYAML != "" {
		parsed, perr := compose.Parse([]byte(composeYAML))
		if perr != nil {
			return "", false, perr
		}
		if image == "" && parsed.Image == "" {
			return "", false, fmt.Errorf("image is empty: pass image in the request or set it on the primary service")
		}
	}

	mu := d.svcLock(name)
	if !mu.TryLock() {
		return "", true, nil
	}
	// Remember the previous project directory so a failed deploy can point the
	// service record back at what is still running.
	prevWorkdir := ""
	if cur, gerr := d.st.GetService(name); gerr == nil && cur != nil {
		prevWorkdir = cur.Workdir
	}
	// Register the job before touching any state so DrainIfIdle cannot miss it.
	d.activeMu.Lock()
	d.active++
	d.activeMu.Unlock()
	releaseActive := func() {
		d.activeMu.Lock()
		d.active--
		d.activeMu.Unlock()
	}

	if err := d.st.CreateServiceIfMissing(name); err != nil {
		releaseActive()
		mu.Unlock()
		return "", false, err
	}
	if composeYAML != "" {
		if err := writeFileAtomic(d.sourcePath(name), []byte(composeYAML), 0o644); err != nil {
			releaseActive()
			mu.Unlock()
			return "", false, err
		}
	}
	if workdir != "" {
		if err := d.st.SetServiceWorkdir(name, workdir); err != nil {
			releaseActive()
			mu.Unlock()
			return "", false, err
		}
	}
	jobID = newJobID()
	if err := d.st.CreateDeployment(jobID, name, image); err != nil {
		releaseActive()
		mu.Unlock()
		return "", false, err
	}
	d.registerCanary(jobID)
	go func() {
		defer mu.Unlock()
		defer releaseActive()
		defer d.releaseCanary(jobID)
		defer func() {
			if fn := d.onDeployDone; fn != nil {
				fn()
			}
		}()
		d.runDeploy(jobID, name, image, workdir, prevWorkdir)
	}()
	return jobID, false, nil
}

// DrainIfIdle marks the deployer as draining and reports whether no
// deployment is currently queued or running. While draining, API handlers
// reject new work; deployments already queued still run to completion.
func (d *Deployer) DrainIfIdle() bool {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	d.draining = true
	return d.active == 0
}

// Draining reports whether new deployments should be rejected (upgrade pending).
func (d *Deployer) Draining() bool {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	return d.draining
}

// ListActiveDeployments returns jobs that are queued or running.
func (d *Deployer) ListActiveDeployments() ([]store.Deployment, error) {
	return d.st.ListActiveDeployments()
}

// LiveServers returns the servers currently routed for a service based on its
// running primary container, mirroring the reconcile rules (singleton is
// unweighted, bluegreen uses the configured new weight).
func (d *Deployer) LiveServers(ctx context.Context, name string) ([]nginx.Server, bool) {
	svc, err := d.st.GetService(name)
	if err != nil || svc == nil || svc.CurrentContainer == "" {
		return nil, false
	}
	ref, err := d.inspectRef(ctx, svc.CurrentContainer)
	if err != nil || !ref.running || !ref.primary || ref.endpoint == "" {
		return nil, false
	}
	weight := d.effWeightNew(svc, nil)
	if ref.slot == singletonSlot {
		weight = 0
	}
	return []nginx.Server{d.mkServer(ref.endpoint, weight)}, true
}

// ServiceNames lists services known to the store.
func (d *Deployer) ServiceNames(ctx context.Context) []string {
	svcs, err := d.st.ListServices()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(svcs))
	for i := range svcs {
		out = append(out, svcs[i].Name)
	}
	return out
}

// WaitDeployment polls until the deployment job reaches a terminal state and
// returns status, last step and error message.
func (d *Deployer) WaitDeployment(ctx context.Context, jobID string) (status, step, errMsg string, err error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		dep, gerr := d.st.GetDeployment(jobID)
		if gerr != nil {
			return "", "", "", gerr
		}
		status, step, errMsg = dep.Status, dep.Step, dep.Error
		if status == "succeeded" || status == "failed" {
			return status, step, errMsg, nil
		}
		select {
		case <-ctx.Done():
			return status, step, errMsg, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (d *Deployer) registerCanary(jobID string) {
	d.canaryMu.Lock()
	defer d.canaryMu.Unlock()
	if d.canaryCh == nil {
		d.canaryCh = map[string]chan struct{}{}
	}
	d.canaryCh[jobID] = make(chan struct{})
}

func (d *Deployer) markCanaryStarted(jobID string) {
	d.canaryMu.Lock()
	ch := d.canaryCh[jobID]
	d.canaryMu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func (d *Deployer) releaseCanary(jobID string) {
	d.canaryMu.Lock()
	delete(d.canaryCh, jobID)
	d.canaryMu.Unlock()
}

func (d *Deployer) canaryStartedCh(jobID string) <-chan struct{} {
	d.canaryMu.Lock()
	defer d.canaryMu.Unlock()
	return d.canaryCh[jobID]
}

// WaitDeploymentDetached waits until the deployment reaches a terminal state
// or, for bluegreen with a canary window, until the canary routing is in place
// and the remaining observation runs in the background (detached=true).
func (d *Deployer) WaitDeploymentDetached(ctx context.Context, jobID string) (status, step, errMsg string, detached bool, err error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	ch := d.canaryStartedCh(jobID)
	for {
		dep, gerr := d.st.GetDeployment(jobID)
		if gerr != nil {
			return "", "", "", false, gerr
		}
		status, step, errMsg = dep.Status, dep.Step, dep.Error
		if status == "succeeded" || status == "failed" {
			return status, step, errMsg, false, nil
		}
		select {
		case <-ctx.Done():
			return status, step, errMsg, false, ctx.Err()
		case <-ch:
			if d2, e2 := d.st.GetDeployment(jobID); e2 == nil && (d2.Status == "succeeded" || d2.Status == "failed") {
				return d2.Status, d2.Step, d2.Error, false, nil
			}
			return status, step, errMsg, true, nil
		case <-ticker.C:
		}
	}
}

// workdirDigest hashes the contents of a deploy bundle directory (relative
// path + content hash per regular file) so that changes to extra files (.env,
// bind-mount sources) are part of the deploy identity, not just compose+image.
func workdirDigest(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		f, oerr := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
		if oerr != nil {
			return "", oerr
		}
		fh := sha256.New()
		_, cerr := io.Copy(fh, f)
		closeErr := f.Close()
		if cerr := errors.Join(cerr, closeErr); cerr != nil {
			return "", cerr
		}
		fmt.Fprintf(h, "%d:%s:%x\n", len(rel), rel, fh.Sum(nil))
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), nil
}

func (d *Deployer) runDeploy(jobID, name, image, newWorkdir, prevWorkdir string) {
	jl := newJobLog()
	defer jl.close()
	ctx := withJobLog(context.Background(), jl)
	log := d.log.With("service", name, "job", jobID)

	// A deploy writes the new bundle as the service workdir before it runs.
	// Unless the deploy completes, the previous project directory (still used
	// by the serving container) must remain the recorded workdir.
	workdirChanged := newWorkdir != "" && newWorkdir != prevWorkdir
	committed := false

	bound := false
	defer func() {
		if !bound {
			// The deploy ended before a slot existed (validation error, pull
			// failure, idempotent no-op): keep the logs under a job-named dir.
			dir := filepath.Join(d.dataDir, "slots", name+"-job-"+jobID)
			if err := jl.bind(dir); err != nil {
				log.Warn("write deploy logs", "dir", dir, "err", err)
			}
		}
	}()

	stepStart := time.Now()
	setStep := func(step string) {
		jl.step("step: %s (+%s)", step, time.Since(stepStart).Round(time.Millisecond))
		stepStart = time.Now()
		_ = d.st.UpdateDeployment(jobID, "running", step, "")
	}
	fail := func(step string, cause error) {
		if !committed && workdirChanged {
			if werr := d.st.SetServiceWorkdir(name, prevWorkdir); werr != nil {
				log.Warn("restore recorded workdir failed", "workdir", prevWorkdir, "err", werr)
			}
		}
		log.Error("deploy failed", "step", step, "err", cause)
		jl.step("finished: failed at step %q: %v", step, cause)
		_ = d.st.FinishDeployment(jobID, "failed", step, cause.Error())
	}
	succeed := func(step string) {
		committed = true
		log.Info("deploy succeeded", "step", step)
		jl.step("finished: succeeded (%s)", step)
		_ = d.st.FinishDeployment(jobID, "succeeded", step, "")
	}

	ver := d.version
	if ver == "" {
		ver = "dev"
	}
	jl.header("dockroll %s | job %s | service %s", ver, jobID, name)
	jl.header("requested image: %s", orPlaceholder(image, "(from compose)"))
	setStep("start")
	svc, err := d.st.GetService(name)
	if err != nil {
		fail("load service", err)
		return
	}

	setStep("load compose")
	src, err := os.ReadFile(d.sourcePath(name))
	if err != nil {
		fail("load compose", fmt.Errorf("no compose stored for service %s; send \"compose\" in the deploy request first: %w", name, err))
		return
	}
	jl.op("source compose: %s", d.sourcePath(name))
	jl.block("source compose", string(src))
	parsed, err := compose.Parse(src)
	if err != nil {
		fail("parse compose", err)
		return
	}

	effectiveImage := image
	if effectiveImage == "" {
		effectiveImage = parsed.Image
	}
	if effectiveImage == "" {
		fail("resolve image", fmt.Errorf("image is empty (request and compose primary image)"))
		return
	}

	jl.header("image: %s", effectiveImage)
	projectDir := svc.Workdir
	if projectDir == "" {
		projectDir = filepath.Join(d.dataDir, "compose")
	}
	extraDigest, err := workdirDigest(svc.Workdir)
	if err != nil {
		fail("read bundle", err)
		return
	}

	if parsed.Strategy == "singleton" {
		slotDir := d.slotDir(name, singletonSlot)
		if err := os.MkdirAll(slotDir, 0o755); err == nil {
			if lerr := jl.bind(slotDir); lerr != nil {
				log.Warn("write deploy logs", "dir", slotDir, "err", lerr)
			} else {
				bound = true
			}
		}
		d.runSingletonDeploy(ctx, jl, log, name, svc, effectiveImage, src, parsed, projectDir, prevWorkdir, extraDigest, setStep, fail, succeed)
		return
	}

	xd := &parsed.Dockroll
	targetPort := d.effTargetPort(svc, xd, parsed.TargetPort)
	if targetPort <= 0 {
		fail("resolve target port", fmt.Errorf("cannot determine container port: set x-dockroll.port or services.%s.container_port", name))
		return
	}
	healthPath := d.effHealthPath(svc, xd)
	healthTimeout := time.Duration(d.cfg.Defaults.HealthTimeout) * time.Second
	weightNew := d.effWeightNew(svc, xd)
	weightOld := d.effWeightOld(svc, xd)
	stopTimeout := d.effStopTimeout(svc, xd)
	canarySeconds := d.effCanary(svc, xd)
	jl.header("settings: target_port=%d health_path=%q canary=%ds weights=%d:%d stop_timeout=%ds workdir=%s",
		targetPort, healthPath, canarySeconds, weightNew, weightOld, stopTimeout, projectDir)

	setStep("pull image")
	jl.op("pull image %s", effectiveImage)
	if err := d.dk.ImagePull(ctx, effectiveImage); err != nil {
		fail("pull image", err)
		return
	}
	setStep("inspect image")
	img, err := d.dk.ImageInspect(ctx, effectiveImage)
	if err != nil {
		fail("inspect image", err)
		return
	}
	jl.header("image id: %s", img.ID)
	if len(img.RepoDigests) > 0 {
		jl.header("image digest: %s", strings.Join(img.RepoDigests, ", "))
	}

	specHash := deploymentSpecHash(src, effectiveImage, extraDigest, d.ng.Kind(), d.ng.Network())
	jl.op("spec hash=%s (bundle=%s)", specHash, orPlaceholder(extraDigest, "none"))

	// Locate the currently active primary container.
	var old *containerRef
	if svc.CurrentContainer != "" {
		if ref, err := d.inspectRef(ctx, svc.CurrentContainer); err == nil && ref.running && ref.endpoint != "" {
			old = ref
			jl.op("current: slot=%s container=%s endpoint=%s image=%s", ref.slot, shortID(ref.id), ref.endpoint, ref.imageID)
		} else {
			log.Warn("current container not usable", "container", svc.CurrentContainer, "err", err)
			jl.op("current container %s not usable: %v", svc.CurrentContainer, err)
		}
	} else {
		jl.op("no current container recorded")
	}

	// Idempotent: same image and same compose content already serving. The
	// new bundle is unused, so restore the recorded workdir (which keeps the
	// running container's relative files intact) and let it be pruned.
	if old != nil && old.imageID == img.ID && old.specHash == specHash {
		if workdirChanged {
			_ = d.st.SetServiceWorkdir(name, prevWorkdir)
		}
		if err := d.st.SetServiceCurrent(name, old.id, effectiveImage, old.hostPort); err == nil {
			succeed("already up to date")
		} else {
			fail("update service", err)
		}
		return
	}

	newPort := 0
	slotID := ""
	if d.ng.Kind() == nginx.AddressHostPort {
		setStep("allocate port")
		newPort, err = d.allocPort(ctx, name)
		if err != nil {
			fail("allocate port", err)
			return
		}
		slotID = strconv.Itoa(newPort)
	} else {
		setStep("allocate slot")
		slotID, err = randHex(4)
		if err != nil {
			fail("allocate slot", err)
			return
		}
	}
	releaseNew := func() {
		if newPort > 0 {
			d.releasePort(newPort)
			newPort = 0
		}
	}

	project := projectName(name, slotID)
	slotDir := d.slotDir(name, slotID)
	slotPath := d.slotFile(name, slotID)
	if err := os.MkdirAll(slotDir, 0o755); err != nil {
		releaseNew()
		fail("create slot dir", err)
		return
	}
	if lerr := jl.bind(slotDir); lerr != nil {
		log.Warn("write deploy logs", "dir", slotDir, "err", lerr)
	} else {
		bound = true
	}
	hostPortText := "-"
	if newPort > 0 {
		hostPortText = strconv.Itoa(newPort)
	}
	jl.header("slot: %s | host port: %s | project: %s | dir: %s", slotID, hostPortText, project, slotDir)

	network := ""
	if d.ng.Kind() == nginx.AddressNetwork {
		network = d.ng.Network()
	}
	rendered, err := compose.Render(src, compose.RenderInput{
		SlotPort:    newPort,
		SlotID:      slotID,
		Service:     name,
		Image:       effectiveImage,
		TargetPort:  targetPort,
		Network:     network,
		ProjectDir:  projectDir,
		SpecHash:    specHash,
		ProjectName: project,
	})
	if err != nil {
		releaseNew()
		fail("render compose", err)
		return
	}
	jl.op("rendered compose: %s", slotPath)
	jl.block("rendered compose", string(rendered))
	if err := writeFileAtomic(slotPath, rendered, 0o644); err != nil {
		releaseNew()
		fail("write compose", err)
		return
	}

	setStep("compose up")
	if out, err := d.runCompose(ctx, "-p", project, "-f", slotPath, "--project-directory", projectDir, "up", "-d", "--remove-orphans"); err != nil {
		log.Error("compose up failed", "output", out)
		d.teardownSlot(ctx, name, slotID, projectDir, stopTimeout)
		releaseNew()
		fail("compose up", err)
		return
	}

	setStep("find primary container")
	newRef, err := d.findPrimary(ctx, name, slotID)
	if err != nil {
		d.teardownSlot(ctx, name, slotID, projectDir, stopTimeout)
		releaseNew()
		fail("find primary container", err)
		return
	}
	jl.op("primary container: id=%s endpoint=%s image=%s", shortID(newRef.id), newRef.endpoint, newRef.imageID)
	failNew := func(step string, cause error) {
		d.teardownSlot(ctx, name, slotID, projectDir, stopTimeout)
		releaseNew()
		fail(step, cause)
	}

	setStep("wait healthy")
	healthStart := time.Now()
	if err := d.waitHealthy(ctx, newRef.endpoint, healthPath, healthTimeout); err != nil {
		failNew("wait healthy", err)
		return
	}
	jl.step("healthy: http://%s%s is 2xx after %s", newRef.endpoint, healthPath, time.Since(healthStart).Round(time.Millisecond))

	setStep("update upstream")
	writeUpstream := func(servers []nginx.Server) (prev []byte, existed bool, err error) {
		content := d.ng.RenderUpstream(name, servers, d.cfg.Defaults.Keepalive)
		jl.op("write upstream %s:", d.ng.UpstreamPath(name))
		jl.block("upstream content", string(content))
		err = d.ng.WithLock(func() error {
			var changed bool
			var werr error
			prev, existed, changed, werr = d.ng.WriteUpstream(name, content)
			if werr != nil {
				jl.op("write upstream failed: %v", werr)
				return werr
			}
			if !changed {
				jl.op("upstream file unchanged")
				return nil
			}
			if rerr := d.ng.Reload(ctx); rerr != nil {
				jl.op("nginx validate/reload failed: %v", rerr)
				_ = d.ng.RestoreUpstream(name, prev, existed)
				jl.op("restored previous upstream file")
				return rerr
			}
			jl.op("nginx config validated (nginx -t) and reloaded")
			return nil
		})
		return prev, existed, err
	}
	restoreOldOnly := func() {
		if old == nil {
			return
		}
		jl.step("rollback: restoring upstream with old slot only")
		if _, _, err := writeUpstream([]nginx.Server{d.mkServer(old.endpoint, weightNew)}); err != nil {
			log.Error("rollback: restore old upstream failed", "err", err)
			jl.op("rollback: restore old upstream failed: %v", err)
		}
	}
	rollbackToOld := func(step string, cause error) {
		restoreOldOnly()
		failNew(step, cause)
	}

	// canarySeconds <= 0 means no weighted phase: route straight to the new slot.
	// Keeping both slots in the upstream even briefly can break clients when
	// index.html and the chunks it references are served by different slots.
	useCanary := old != nil && canarySeconds > 0
	if useCanary {
		jl.step("canary routing: new=%s weight=%d, old=%s weight=%d", newRef.endpoint, weightNew, old.endpoint, weightOld)
		if _, _, err := writeUpstream([]nginx.Server{
			d.mkServer(newRef.endpoint, weightNew),
			d.mkServer(old.endpoint, weightOld),
		}); err != nil {
			failNew("update upstream", err)
			return
		}
	} else {
		jl.step("routing: new=%s weight=%d", newRef.endpoint, weightNew)
		if _, _, err := writeUpstream([]nginx.Server{d.mkServer(newRef.endpoint, weightNew)}); err != nil {
			failNew("update upstream", err)
			return
		}
	}

	// Canary window: new weight >> old weight while both are in the upstream.
	// Once routing is in place the serial task queue is released; this job
	// keeps running in the background until cutover or rollback.
	if useCanary {
		canary := time.Duration(canarySeconds) * time.Second
		d.markCanaryStarted(jobID)
		setStep("canary")
		jl.step("canary window started: %s", canary)
		deadline := time.Now().Add(canary)
		for {
			if !time.Now().Before(deadline) {
				break
			}
			ins, err := d.dk.ContainerInspect(ctx, newRef.id)
			if err != nil || !ins.State.Running {
				cause := errors.New("new container exited during canary")
				if err != nil {
					cause = fmt.Errorf("inspect new container during canary: %w", err)
				}
				rollbackToOld("canary", cause)
				return
			}
			if err := d.healthOnce(ctx, newRef.endpoint, healthPath); err != nil {
				rollbackToOld("canary", fmt.Errorf("new container became unhealthy during canary: %w", err))
				return
			}
			if oi, err := d.dk.ContainerInspect(ctx, old.id); err != nil || !oi.State.Running {
				log.Warn("old container exited during canary, cutting over early")
				jl.step("old container exited during canary; cutting over early")
				break
			}
			sleep := 2 * time.Second
			if rem := time.Until(deadline); rem < sleep {
				sleep = rem
			}
			if sleep <= 0 {
				break
			}
			time.Sleep(sleep)
		}
		jl.step("canary window finished")
	}

	setStep("cut over")
	if _, _, err := writeUpstream([]nginx.Server{d.mkServer(newRef.endpoint, weightNew)}); err != nil {
		rollbackToOld("cut over", err)
		return
	}
	jl.step("traffic cut over to %s (container %s)", newRef.endpoint, shortID(newRef.id))
	if err := d.st.SetServiceCurrent(name, newRef.id, effectiveImage, newPort); err != nil {
		log.Warn("update service record failed", "err", err)
		jl.op("update service record failed: %v", err)
	}

	if old != nil {
		setStep("teardown old slot")
		if old.slot != "" {
			d.teardownSlot(ctx, name, old.slot, old.projectDir, stopTimeout)
		} else {
			// Container from an older version without slot labels.
			octx, cancel := context.WithTimeout(context.Background(), time.Duration(stopTimeout+15)*time.Second)
			_ = d.dk.ContainerStop(octx, old.id, stopTimeout)
			_ = d.dk.ContainerRemove(octx, old.id, true)
			cancel()
			jl.op("stopped and removed legacy container %s", shortID(old.id))
		}
		if old.imageID != "" && old.imageID != img.ID {
			setStep("prune old image")
			gctx, gcancel := context.WithTimeout(context.Background(), 60*time.Second)
			if err := d.dk.ImageRemove(gctx, old.imageID); err != nil {
				log.Info("old image kept", "image", old.imageID, "reason", err.Error())
				jl.op("old image %s kept: %v", old.imageID, err)
			} else {
				jl.op("old image %s removed", old.imageID)
			}
			gcancel()
		}
		if old.hostPort > 0 && old.hostPort != newPort {
			d.releasePort(old.hostPort)
		}
		jl.step("old slot %s retired", old.slot)
	}
	succeed("done")
}

// --- reconcile on startup ---------------------------------------------------

// Reconcile aligns DB state with what actually runs: interrupted jobs are
// marked failed, orphan slots (e.g. crash mid-canary) are removed, and a lost
// "current" container reference is re-adopted from docker labels.
func (d *Deployer) Reconcile(ctx context.Context) {
	if err := d.st.MarkInterruptedDeployments(); err != nil {
		d.log.Warn("mark interrupted deployments", "err", err)
	}
	svcs, err := d.st.ListServices()
	if err != nil {
		d.log.Warn("reconcile: list services", "err", err)
		return
	}
	for i := range svcs {
		s := &svcs[i]
		containers, err := d.dk.ContainerList(ctx, true, []string{LabelService + "=" + s.Name})
		if err != nil {
			d.log.Warn("reconcile: list containers", "service", s.Name, "err", err)
			continue
		}
		var cur *containerRef
		if s.CurrentContainer != "" {
			if ref, err := d.inspectRef(ctx, s.CurrentContainer); err == nil && ref.running && ref.primary {
				cur = ref
			}
		}
		if cur == nil {
			var best *docker.ContainerSummary
			for k := range containers {
				c := &containers[k]
				if c.State != "running" || c.Labels[LabelPrimary] != "true" || c.Labels["com.docker.compose.oneoff"] == "True" {
					continue
				}
				if best == nil || c.Created > best.Created {
					best = c
				}
			}
			if best != nil {
				if ref, err := d.inspectRef(ctx, best.ID); err == nil && ref.running {
					cur = ref
					_ = d.st.SetServiceCurrent(s.Name, ref.id, best.Image, ref.hostPort)
					d.log.Info("adopted running container", "service", s.Name, "container", ref.id)
				}
			} else if s.CurrentContainer != "" {
				_ = d.st.SetServiceCurrent(s.Name, "", "", 0)
			}
		}
		curSlot := ""
		if cur != nil {
			curSlot = cur.slot
		}
		orphanSlots := map[string]string{} // slot -> projectDir
		var legacy []string
		for _, c := range containers {
			if cur != nil && c.ID == cur.id {
				continue
			}
			slot := c.Labels[LabelSlot]
			if slot == "" {
				legacy = append(legacy, c.ID)
				continue
			}
			if slot == curSlot {
				continue
			}
			if _, ok := orphanSlots[slot]; !ok {
				orphanSlots[slot] = c.Labels[LabelProjectDir]
			}
		}
		for slot, pdir := range orphanSlots {
			d.log.Info("removing orphan slot", "service", s.Name, "slot", slot)
			d.teardownSlot(ctx, s.Name, slot, pdir, 5)
		}
		for _, id := range legacy {
			d.log.Info("removing unmanaged container", "service", s.Name, "container", id)
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_ = d.dk.ContainerStop(cctx, id, 5)
			_ = d.dk.ContainerRemove(cctx, id, true)
			cancel()
		}
		if cur == nil {
			// The service has no current container (removed externally or a
			// crash left only stale state). Leave the upstream file alone when
			// there never was routing, but clear the server lines of an
			// existing one so nginx stops probing a dead endpoint forever.
			if _, serr := os.Stat(d.ng.UpstreamPath(s.Name)); serr == nil {
				_ = d.ng.WithLock(func() error {
					content := d.ng.RenderUpstream(s.Name, nil, d.cfg.Defaults.Keepalive)
					_, _, changed, werr := d.ng.WriteUpstream(s.Name, content)
					if werr != nil {
						d.log.Warn("reconcile: clear upstream failed", "service", s.Name, "err", werr)
						return nil
					}
					if changed {
						if rerr := d.ng.Reload(ctx); rerr != nil {
							d.log.Warn("reconcile: nginx reload failed", "service", s.Name, "err", rerr)
						}
					}
					return nil
				})
			}
			continue
		}
		if cur != nil && cur.endpoint != "" {
			// Always reconcile the upstream against the current address scheme:
			// changing nginx.mode/network changes the endpoint computed above,
			// and WriteUpstream is a no-op when the file already matches.
			weight := d.effWeightNew(s, nil)
			if cur.slot == singletonSlot {
				// singleton keeps a single unweighted server
				weight = 0
			}
			_ = d.ng.WithLock(func() error {
				content := d.ng.RenderUpstream(s.Name, []nginx.Server{d.mkServer(cur.endpoint, weight)}, d.cfg.Defaults.Keepalive)
				_, _, changed, werr := d.ng.WriteUpstream(s.Name, content)
				if werr != nil {
					d.log.Warn("reconcile: write upstream failed", "service", s.Name, "err", werr)
					return nil
				}
				if changed {
					if rerr := d.ng.Reload(ctx); rerr != nil {
						d.log.Warn("reconcile: nginx reload failed", "service", s.Name, "err", rerr)
					}
				}
				return nil
			})
		}
	}
}

// --- views ------------------------------------------------------------------

type ServiceView struct {
	Name             string `json:"name"`
	Strategy         string `json:"strategy"`
	CurrentImage     string `json:"current_image"`
	CurrentContainer string `json:"current_container"`
	CurrentPort      int    `json:"current_port"`
	Endpoint         string `json:"endpoint"`
	Running          bool   `json:"running"`
	ContainerPort    int    `json:"container_port"`
	HealthPath       string `json:"health_path"`
	Workdir          string `json:"workdir"`
	CanarySeconds    int    `json:"canary_seconds"`
	WeightNew        int    `json:"weight_new"`
	WeightOld        int    `json:"weight_old"`
	StopTimeout      int    `json:"stop_timeout"`
	UpdatedAt        string `json:"updated_at"`
	Slot             string `json:"slot"`
	SlotDir          string `json:"slot_dir"`
}

func (d *Deployer) ListServices(ctx context.Context) ([]ServiceView, error) {
	svcs, err := d.st.ListServices()
	if err != nil {
		return nil, err
	}
	out := make([]ServiceView, 0, len(svcs))
	for i := range svcs {
		s := &svcs[i]
		var xd *compose.DockrollExt
		inferred := 0
		strategy := ""
		if src, rerr := os.ReadFile(d.sourcePath(s.Name)); rerr == nil {
			if p, perr := compose.Parse(src); perr == nil {
				xd = &p.Dockroll
				inferred = p.TargetPort
				strategy = p.Strategy
			}
		}
		v := ServiceView{
			Name:             s.Name,
			Strategy:         strategy,
			CurrentImage:     s.CurrentImage,
			CurrentContainer: s.CurrentContainer,
			CurrentPort:      s.CurrentPort,
			ContainerPort:    d.effTargetPort(s, xd, inferred),
			HealthPath:       d.effHealthPath(s, xd),
			Workdir:          s.Workdir,
			CanarySeconds:    d.effCanary(s, xd),
			WeightNew:        d.effWeightNew(s, xd),
			WeightOld:        d.effWeightOld(s, xd),
			StopTimeout:      d.effStopTimeout(s, xd),
			UpdatedAt:        s.UpdatedAt,
		}
		if v.ContainerPort <= 0 {
			v.ContainerPort = 80
		}
		if s.CurrentContainer != "" {
			if ref, err := d.inspectRef(ctx, s.CurrentContainer); err == nil {
				v.Running = ref.running
				v.Endpoint = ref.endpoint
				if ref.hostPort > 0 {
					v.CurrentPort = ref.hostPort
				}
				if ref.containerPort > 0 {
					v.ContainerPort = ref.containerPort
				}
				if ref.slot != "" {
					v.Slot = ref.slot
					v.SlotDir = d.slotDir(s.Name, ref.slot)
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func orPlaceholder(s, placeholder string) string {
	if strings.TrimSpace(s) == "" {
		return placeholder
	}
	return s
}

// ReloadNginx validates and reloads nginx under the global transaction lock.
// It is used after out-of-band config changes (e.g. site releases or secrets)
// so they share the lock with upstream writes and image swaps.
func (d *Deployer) ReloadNginx(ctx context.Context) error {
	return d.ng.WithLock(func() error { return d.ng.Reload(ctx) })
}

// singletonSlot is the fixed slot label used by singleton deployments (the
// default strategy): one compose project per service, replaced in place.
const singletonSlot = "singleton"

// runSingletonDeploy replaces a service in place (default strategy): a single
// fixed "singleton" project, no second instance and no canary/weights. Traffic is
// routed to the live container via a single-server upstream, so there is a
// short gap between compose stopping the old container and the new one passing
// its health check. On failure the previous image is recreated and the service
// record plus upstream are refreshed to match what is actually running.
func (d *Deployer) runSingletonDeploy(ctx context.Context, jl *jobLog, log *slog.Logger, name string, svc *store.Service, image string, src []byte, parsed *compose.Parsed, projectDir, prevWorkdir, extraDigest string, setStep func(string), fail func(string, error), succeed func(string)) {
	project := projectName(name, singletonSlot)
	slotDir := d.slotDir(name, singletonSlot)
	slotPath := d.slotFile(name, singletonSlot)

	xd := &parsed.Dockroll
	targetPort := d.effTargetPort(svc, xd, parsed.TargetPort)
	if targetPort <= 0 {
		fail("resolve target port", fmt.Errorf("cannot determine container port: set x-dockroll.port or services.%s.container_port", name))
		return
	}
	healthPath := d.effHealthPath(svc, xd)
	healthTimeout := time.Duration(d.cfg.Defaults.HealthTimeout) * time.Second
	stopTimeout := d.effStopTimeout(svc, xd)
	jl.header("strategy: singleton | project: %s", project)
	jl.header("settings: target_port=%d health_path=%q stop_timeout=%ds workdir=%s",
		targetPort, healthPath, stopTimeout, projectDir)

	setStep("pull image")
	jl.op("pull image %s", image)
	if err := d.dk.ImagePull(ctx, image); err != nil {
		fail("pull image", err)
		return
	}
	setStep("inspect image")
	img, err := d.dk.ImageInspect(ctx, image)
	if err != nil {
		fail("inspect image", err)
		return
	}
	jl.header("image id: %s", img.ID)
	if len(img.RepoDigests) > 0 {
		jl.header("image digest: %s", strings.Join(img.RepoDigests, ", "))
	}

	specHash := deploymentSpecHash(src, image, extraDigest, d.ng.Kind(), d.ng.Network())
	jl.op("spec hash=%s (bundle=%s)", specHash, orPlaceholder(extraDigest, "none"))

	var old *containerRef
	if svc.CurrentContainer != "" {
		if ref, err := d.inspectRef(ctx, svc.CurrentContainer); err == nil && ref.running {
			old = ref
			jl.op("current: slot=%s container=%s endpoint=%s image=%s", ref.slot, shortID(ref.id), ref.endpoint, ref.imageID)
		} else {
			log.Warn("current container not usable", "container", svc.CurrentContainer, "err", err)
			jl.op("current container %s not usable: %v", svc.CurrentContainer, err)
		}
	} else {
		jl.op("no current container recorded")
	}
	// Only the singleton slot with identical image + compose counts as up to
	// date; a different slot means the service is switching strategy. The new
	// bundle is unused in that case, so restore the previous workdir.
	if old != nil && old.slot == singletonSlot && old.imageID == img.ID && old.specHash == specHash {
		if projectDir != "" && projectDir != prevWorkdir {
			_ = d.st.SetServiceWorkdir(name, prevWorkdir)
		}
		if err := d.st.SetServiceCurrent(name, old.id, image, old.hostPort); err == nil {
			succeed("already up to date")
		} else {
			fail("update service", err)
		}
		return
	}

	// Host-port scheme reuses the slot's recorded port for in-place replacement.
	// When the previous deployment lives in another project (strategy switch) a
	// fresh port is allocated so both projects can coexist until cut over.
	slotPort := 0
	allocated := false
	if d.ng.Kind() == nginx.AddressHostPort {
		switch {
		case old != nil && old.slot == singletonSlot && old.hostPort > 0:
			slotPort = old.hostPort
		case old == nil && svc.CurrentPort > 0:
			slotPort = svc.CurrentPort
		default:
			setStep("allocate port")
			p, perr := d.allocPort(ctx, name)
			if perr != nil {
				fail("allocate port", perr)
				return
			}
			slotPort = p
			allocated = true
		}
	}
	releaseAllocated := func() {
		if allocated {
			d.releasePort(slotPort)
			allocated = false
		}
	}
	hostPortText := "-"
	if slotPort > 0 {
		hostPortText = strconv.Itoa(slotPort)
	}
	jl.header("slot: %s | host port: %s | project: %s | dir: %s", singletonSlot, hostPortText, project, slotDir)

	network := ""
	if d.ng.Kind() == nginx.AddressNetwork {
		network = d.ng.Network()
	}
	writeSlot := func(imgRef string) error {
		rendered, rerr := compose.Render(src, compose.RenderInput{
			SlotPort:    slotPort,
			SlotID:      singletonSlot,
			Service:     name,
			Image:       imgRef,
			TargetPort:  targetPort,
			Network:     network,
			ProjectDir:  projectDir,
			SpecHash:    specHash,
			ProjectName: project,
		})
		if rerr != nil {
			return fmt.Errorf("render compose: %w", rerr)
		}
		jl.block("rendered compose", string(rendered))
		if werr := writeFileAtomic(slotPath, rendered, 0o644); werr != nil {
			return fmt.Errorf("write compose: %w", werr)
		}
		return nil
	}
	// Keep the previous singleton compose file: an in-place replace removes the
	// old container, so a failed deploy must restore this exact rendered compose
	// (its image, ports and settings), not just re-render the new source.
	var prevRendered []byte
	if old != nil && old.slot == singletonSlot {
		if b, rerr := os.ReadFile(slotPath); rerr == nil && len(b) > 0 {
			prevRendered = b
		}
	}
	if err := writeSlot(image); err != nil {
		releaseAllocated()
		fail("render compose", err)
		return
	}
	jl.op("rendered compose: %s", slotPath)

	writeUpstream := func(endpoint string) error {
		content := d.ng.RenderUpstream(name, []nginx.Server{d.mkServer(endpoint, 0)}, d.cfg.Defaults.Keepalive)
		jl.op("write upstream %s:", d.ng.UpstreamPath(name))
		jl.block("upstream content", string(content))
		return d.ng.WithLock(func() error {
			prev, existed, changed, werr := d.ng.WriteUpstream(name, content)
			if werr != nil {
				jl.op("write upstream failed: %v", werr)
				return werr
			}
			if !changed {
				jl.op("upstream file unchanged")
				return nil
			}
			if rerr := d.ng.Reload(ctx); rerr != nil {
				jl.op("nginx validate/reload failed: %v", rerr)
				_ = d.ng.RestoreUpstream(name, prev, existed)
				jl.op("restored previous upstream file")
				return rerr
			}
			jl.op("nginx config validated (nginx -t) and reloaded")
			return nil
		})
	}

	rollback := func(step string, cause error) {
		// Strategy switch: the previous deployment lives in another project and
		// was never touched; drop the partial singleton project and keep it serving.
		if old != nil && old.slot != "" && old.slot != singletonSlot {
			jl.step("rollback: previous slot %s untouched; removing partial singleton project", old.slot)
			d.teardownSlot(ctx, name, singletonSlot, projectDir, stopTimeout)
			releaseAllocated()
			fail(step, cause)
			return
		}
		if old != nil && strings.TrimSpace(svc.CurrentImage) != "" &&
			(len(prevRendered) > 0 || (old.imageID != "" && old.imageID != img.ID)) {
			jl.step("rollback: restoring previous singleton deployment (image %s)", svc.CurrentImage)
			rollbackDir := projectDir
			if len(prevRendered) > 0 {
				// The previous rendered compose belongs to the previous bundle
				// directory; resolve its relative paths there, not in the new
				// (failed) bundle.
				if old.projectDir != "" {
					rollbackDir = old.projectDir
				} else if prevWorkdir != "" {
					rollbackDir = prevWorkdir
				}
				jl.block("rollback compose", string(prevRendered))
				if werr := writeFileAtomic(slotPath, prevRendered, 0o644); werr != nil {
					jl.op("rollback compose restore failed: %v", werr)
					fail(step, cause)
					return
				}
			} else if rerr := writeSlot(svc.CurrentImage); rerr != nil {
				jl.op("rollback render failed: %v", rerr)
				fail(step, cause)
				return
			}
			if out, uerr := d.runCompose(ctx, "-p", project, "-f", slotPath, "--project-directory", rollbackDir, "up", "-d", "--remove-orphans"); uerr != nil {
				jl.op("rollback up failed: %s", out)
				fail(step, cause)
				return
			}
			ref, ferr := d.findPrimary(ctx, name, singletonSlot)
			if ferr != nil {
				jl.op("rollback container not found: %v", ferr)
				fail(step, cause)
				return
			}
			// Network-mode replacement may assign a new IP; host-port keeps the
			// same port. Refresh the upstream for whichever endpoint came back.
			if ref.endpoint != "" {
				if uerr := writeUpstream(ref.endpoint); uerr != nil {
					jl.op("rollback: upstream refresh failed: %v", uerr)
				}
			}
			if serr := d.st.SetServiceCurrent(name, ref.id, svc.CurrentImage, ref.hostPort); serr != nil {
				jl.op("update service record after rollback failed: %v", serr)
			}
			jl.step("rollback finished with previous image %s", svc.CurrentImage)
			fail(step, cause)
			return
		}
		// First deploy (or nothing usable to roll back to): do not leave a
		// half-started singleton project behind.
		_, _ = d.runCompose(ctx, "-p", project, "-f", slotPath, "--project-directory", projectDir, "down", "--remove-orphans")
		d.retireSlotDir(name, singletonSlot)
		releaseAllocated()
		fail(step, cause)
	}

	setStep("compose up")
	if out, uerr := d.runCompose(ctx, "-p", project, "-f", slotPath, "--project-directory", projectDir, "up", "-d", "--remove-orphans"); uerr != nil {
		jl.op("compose up failed: %s", out)
		rollback("compose up", uerr)
		return
	}
	setStep("find primary container")
	newRef, err := d.findPrimary(ctx, name, singletonSlot)
	if err != nil {
		rollback("find primary container", err)
		return
	}
	jl.op("primary container: id=%s endpoint=%s image=%s", shortID(newRef.id), newRef.endpoint, newRef.imageID)

	setStep("wait healthy")
	healthStart := time.Now()
	if err := d.waitHealthy(ctx, newRef.endpoint, healthPath, healthTimeout); err != nil {
		rollback("wait healthy", err)
		return
	}
	jl.step("healthy: http://%s%s is 2xx after %s", newRef.endpoint, healthPath, time.Since(healthStart).Round(time.Millisecond))

	setStep("update upstream")
	if err := writeUpstream(newRef.endpoint); err != nil {
		rollback("update upstream", err)
		return
	}

	setStep("update service")
	if err := d.st.SetServiceCurrent(name, newRef.id, image, newRef.hostPort); err != nil {
		log.Warn("update service record failed", "err", err)
		jl.op("update service record failed: %v", err)
	}

	if old != nil {
		if old.slot != "" && old.slot != singletonSlot {
			setStep("teardown old slot")
			d.teardownSlot(ctx, name, old.slot, old.projectDir, stopTimeout)
			jl.step("old slot %s retired", old.slot)
		} else if old.slot == "" {
			setStep("remove legacy container")
			octx, cancel := context.WithTimeout(context.Background(), time.Duration(stopTimeout+15)*time.Second)
			_ = d.dk.ContainerStop(octx, old.id, stopTimeout)
			_ = d.dk.ContainerRemove(octx, old.id, true)
			cancel()
			jl.op("stopped and removed legacy container %s", shortID(old.id))
		}
		if old.hostPort > 0 && old.hostPort != slotPort {
			d.releasePort(old.hostPort)
		}
		if old.imageID != "" && old.imageID != img.ID {
			setStep("prune old image")
			gctx, gcancel := context.WithTimeout(context.Background(), 60*time.Second)
			if err := d.dk.ImageRemove(gctx, old.imageID); err != nil {
				log.Info("old image kept", "image", old.imageID, "reason", err.Error())
				jl.op("old image %s kept: %v", old.imageID, err)
			} else {
				jl.op("old image %s removed", old.imageID)
			}
			gcancel()
		}
	}
	succeed("done")
}
