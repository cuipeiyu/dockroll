// Package deployer orchestrates container deployments: pull image, start the
// new container, wait until healthy, weight traffic towards it for a canary
// window, then cut over, remove the old container and prune the old image.
package deployer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cuipeiyu/dockworker/internal/config"
	"github.com/cuipeiyu/dockworker/internal/docker"
	"github.com/cuipeiyu/dockworker/internal/nginx"
	"github.com/cuipeiyu/dockworker/internal/store"
)

const (
	LabelService       = "dockworker.service"
	LabelPort          = "dockworker.port"
	LabelContainerPort = "dockworker.containerport"
)

var (
	serviceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	imageRefRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,255}$`)
)

func ValidServiceName(s string) bool { return serviceNameRe.MatchString(s) }
func ValidImageRef(s string) bool    { return imageRefRe.MatchString(s) }

type Deployer struct {
	cfg  *config.Config
	st   *store.Store
	dk   *docker.Client
	ng   *nginx.Manager
	log  *slog.Logger
	pool []int // host port candidates from port_pool (default 30000-50000)

	svcLocks sync.Map // name -> *sync.Mutex

	allocMu  sync.Mutex
	reserved map[int]string

	httpc *http.Client
}

func New(cfg *config.Config, st *store.Store, dk *docker.Client, ng *nginx.Manager, log *slog.Logger) (*Deployer, error) {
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
		pool:     pool,
		reserved: map[int]string{},
		httpc:    &http.Client{Timeout: 2 * time.Second},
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
		env := make([]string, 0, len(sc.Env))
		for k, v := range sc.Env {
			env = append(env, k+"="+v)
		}
		sort.Strings(env)
		if err := st.ApplyServiceConfig(name, store.ServiceConfig{
			ContainerPort: sc.ContainerPort,
			HealthPath:    sc.HealthPath,
			Env:           env,
			Volumes:       sc.Volumes,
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

func (d *Deployer) svcLock(name string) *sync.Mutex {
	v, _ := d.svcLocks.LoadOrStore(name, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func newJobID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

// --- effective settings -----------------------------------------------------

func (d *Deployer) effHealthPath(s *store.Service) string {
	if s.HealthPath != "" {
		return s.HealthPath
	}
	return d.cfg.Defaults.HealthPath
}
func (d *Deployer) effCanary(s *store.Service) int {
	if s.CanarySeconds > 0 {
		return s.CanarySeconds
	}
	return d.cfg.Defaults.CanarySeconds
}
func (d *Deployer) effWeightNew(s *store.Service) int {
	if s.WeightNew > 0 {
		return s.WeightNew
	}
	return d.cfg.Defaults.WeightNew
}
func (d *Deployer) effWeightOld(s *store.Service) int {
	if s.WeightOld > 0 {
		return s.WeightOld
	}
	return d.cfg.Defaults.WeightOld
}
func (d *Deployer) effStopTimeout(s *store.Service) int {
	if s.StopTimeout > 0 {
		return s.StopTimeout
	}
	return d.cfg.Defaults.StopTimeout
}
func (d *Deployer) effContainerPort(s *store.Service, img *docker.ImageInfo) int {
	if s.ContainerPort > 0 {
		return s.ContainerPort
	}
	if img != nil && len(img.Config.ExposedPorts) == 1 {
		for k := range img.Config.ExposedPorts {
			if i := strings.Index(k, "/"); i > 0 {
				if p, err := strconv.Atoi(k[:i]); err == nil && p > 0 {
					return p
				}
			}
		}
	}
	if d.cfg.Defaults.ContainerPort > 0 {
		return d.cfg.Defaults.ContainerPort
	}
	return 80
}

// --- container helpers ------------------------------------------------------

type containerRef struct {
	id            string
	running       bool
	imageID       string
	imageRef      string
	containerPort int
	hostPort      int
	endpoint      string
}

func (d *Deployer) inspectRef(ctx context.Context, id string) (*containerRef, error) {
	ins, err := d.dk.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	ref := &containerRef{
		id:       ins.ID,
		running:  ins.State.Running,
		imageID:  ins.Image,
		imageRef: ins.Config.Image,
	}
	if p, err := strconv.Atoi(ins.Config.Labels[LabelContainerPort]); err == nil && p > 0 {
		ref.containerPort = p
	}
	if d.ng.Kind() == nginx.AddressNetwork {
		if nw, ok := ins.NetworkSettings.Networks[d.ng.Network()]; ok && nw.IPAddress != "" && ref.containerPort > 0 {
			ref.endpoint = net.JoinHostPort(nw.IPAddress, strconv.Itoa(ref.containerPort))
		}
	} else {
		port := 0
		if p, err := strconv.Atoi(ins.Config.Labels[LabelPort]); err == nil && p > 0 {
			port = p
		}
		if port == 0 && ref.containerPort > 0 {
			// Fallback for containers created without the port label.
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

// --- health -----------------------------------------------------------------

func (d *Deployer) healthOnce(ctx context.Context, endpoint, path string) error {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	url := "http://" + endpoint + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := d.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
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

func (d *Deployer) Deploy(name, image string) (jobID string, busy bool, err error) {
	if !ValidServiceName(name) {
		return "", false, fmt.Errorf("invalid service name %q", name)
	}
	if !ValidImageRef(image) {
		return "", false, fmt.Errorf("invalid image reference %q", image)
	}
	mu := d.svcLock(name)
	if !mu.TryLock() {
		return "", true, nil
	}
	if err := d.st.CreateServiceIfMissing(name); err != nil {
		mu.Unlock()
		return "", false, err
	}
	jobID = newJobID()
	if err := d.st.CreateDeployment(jobID, name, image); err != nil {
		mu.Unlock()
		return "", false, err
	}
	go func() {
		defer mu.Unlock()
		d.runDeploy(jobID, name, image)
	}()
	return jobID, false, nil
}

func (d *Deployer) runDeploy(jobID, name, image string) {
	ctx := context.Background()
	log := d.log.With("service", name, "job", jobID)

	setStep := func(step string) {
		_ = d.st.UpdateDeployment(jobID, "running", step, "")
	}
	fail := func(step string, cause error) {
		log.Error("deploy failed", "step", step, "err", cause)
		_ = d.st.FinishDeployment(jobID, "failed", step, cause.Error())
	}
	succeed := func(step string) {
		log.Info("deploy succeeded", "image", image, "step", step)
		_ = d.st.FinishDeployment(jobID, "succeeded", step, "")
	}

	setStep("start")
	svc, err := d.st.GetService(name)
	if err != nil {
		fail("load service", err)
		return
	}

	setStep("pull image")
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
	containerPort := d.effContainerPort(svc, img)
	healthPath := d.effHealthPath(svc)
	healthTimeout := time.Duration(d.cfg.Defaults.HealthTimeout) * time.Second
	weightNew := d.effWeightNew(svc)
	weightOld := d.effWeightOld(svc)
	stopTimeout := d.effStopTimeout(svc)

	// Locate the currently active container (source of truth: docker, verified via DB).
	var old *containerRef
	if svc.CurrentContainer != "" {
		if ref, err := d.inspectRef(ctx, svc.CurrentContainer); err == nil && ref.running && ref.endpoint != "" {
			old = ref
		} else {
			log.Warn("current container not usable", "container", svc.CurrentContainer, "err", err)
		}
	}

	// Idempotent: same image already serving.
	if old != nil && old.imageID == img.ID {
		if err := d.st.SetServiceCurrent(name, old.id, image, old.hostPort); err == nil {
			succeed("already up to date")
		} else {
			fail("update service", err)
		}
		return
	}

	newPort := 0
	if d.ng.Kind() == nginx.AddressHostPort {
		setStep("allocate port")
		newPort, err = d.allocPort(ctx, name)
		if err != nil {
			fail("allocate port", err)
			return
		}
	}

	cname := fmt.Sprintf("dw-%s-%d", name, time.Now().Unix())
	labels := map[string]string{
		LabelService:       name,
		LabelPort:          strconv.Itoa(newPort),
		LabelContainerPort: strconv.Itoa(containerPort),
	}
	spec := docker.RunSpec{
		Name:          cname,
		Image:         image,
		Env:           svc.Env,
		Labels:        labels,
		ContainerPort: containerPort,
		HostPort:      newPort,
		Binds:         svc.Volumes,
		RestartPolicy: "unless-stopped",
	}
	if d.ng.Kind() == nginx.AddressNetwork {
		spec.Network = d.ng.Network()
	}

	setStep("create container")
	newID, err := d.dk.ContainerCreate(ctx, spec)
	if err != nil {
		d.releasePort(newPort)
		fail("create container", err)
		return
	}
	setStep("start container")
	if err := d.dk.ContainerStart(ctx, newID); err != nil {
		_ = d.dk.ContainerRemove(ctx, newID, true)
		d.releasePort(newPort)
		fail("start container", err)
		return
	}
	newRef, err := d.inspectRef(ctx, newID)
	if err != nil || newRef.endpoint == "" {
		d.discardContainer(newID, newPort, 5)
		if err == nil {
			err = fmt.Errorf("container %s has no reachable endpoint", newID)
		}
		fail("inspect new container", err)
		return
	}

	// Failure after this point must stop/remove the new container.
	discardNew := func() {
		d.discardContainer(newID, newPort, 5)
	}

	setStep("wait healthy")
	if err := d.waitHealthy(ctx, newRef.endpoint, healthPath, healthTimeout); err != nil {
		discardNew()
		fail("wait healthy", err)
		return
	}

	setStep("update upstream")
	writeUpstream := func(servers []nginx.Server) (prev []byte, existed bool, err error) {
		content := d.ng.RenderUpstream(name, servers, d.cfg.Defaults.Keepalive)
		prev, existed, changed, werr := d.ng.WriteUpstream(name, content)
		if werr != nil {
			return prev, existed, werr
		}
		if !changed {
			return prev, existed, nil
		}
		if rerr := d.ng.Reload(ctx); rerr != nil {
			_ = d.ng.RestoreUpstream(name, prev, existed)
			return prev, existed, rerr
		}
		return prev, existed, nil
	}
	restoreOldOnly := func() {
		if old == nil {
			return
		}
		if _, _, err := writeUpstream([]nginx.Server{d.mkServer(old.endpoint, weightNew)}); err != nil {
			log.Error("rollback: restore old upstream failed", "err", err)
		}
	}
	rollbackToOld := func(step string, cause error) {
		restoreOldOnly()
		discardNew()
		fail(step, cause)
	}

	if old != nil {
		if _, _, err := writeUpstream([]nginx.Server{
			d.mkServer(newRef.endpoint, weightNew),
			d.mkServer(old.endpoint, weightOld),
		}); err != nil {
			discardNew()
			fail("update upstream", err)
			return
		}
	} else {
		if _, _, err := writeUpstream([]nginx.Server{d.mkServer(newRef.endpoint, weightNew)}); err != nil {
			discardNew()
			fail("update upstream", err)
			return
		}
	}

	// Canary window: new weight >> old weight while both are in the upstream.
	if old != nil {
		if canary := time.Duration(d.effCanary(svc)) * time.Second; canary > 0 {
			setStep("canary")
			deadline := time.Now().Add(canary)
			for {
				if !time.Now().Before(deadline) {
					break
				}
				ins, err := d.dk.ContainerInspect(ctx, newID)
				if err != nil || !ins.State.Running {
					rollbackToOld("canary", fmt.Errorf("new container exited during canary: %v", err))
					return
				}
				if err := d.healthOnce(ctx, newRef.endpoint, healthPath); err != nil {
					rollbackToOld("canary", fmt.Errorf("new container became unhealthy during canary: %w", err))
					return
				}
				if oi, err := d.dk.ContainerInspect(ctx, old.id); err != nil || !oi.State.Running {
					log.Warn("old container exited during canary, cutting over early")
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
		}
	}

	setStep("cut over")
	if _, _, err := writeUpstream([]nginx.Server{d.mkServer(newRef.endpoint, weightNew)}); err != nil {
		rollbackToOld("cut over", err)
		return
	}
	if err := d.st.SetServiceCurrent(name, newID, image, newPort); err != nil {
		log.Warn("update service record failed", "err", err)
	}

	if old != nil {
		setStep("stop old container")
		oldCtx, cancel := context.WithTimeout(context.Background(), time.Duration(stopTimeout+15)*time.Second)
		if err := d.dk.ContainerStop(oldCtx, old.id, stopTimeout); err != nil {
			log.Warn("stop old container failed", "container", old.id, "err", err)
		}
		if err := d.dk.ContainerRemove(oldCtx, old.id, false); err != nil {
			log.Warn("remove old container failed", "container", old.id, "err", err)
		}
		cancel()

		if old.imageID != "" && old.imageID != img.ID {
			setStep("prune old image")
			gctx, gcancel := context.WithTimeout(context.Background(), 60*time.Second)
			if err := d.dk.ImageRemove(gctx, old.imageID); err != nil {
				log.Info("old image kept", "image", old.imageID, "reason", err.Error())
			}
			gcancel()
		}
		if old.hostPort > 0 && old.hostPort != newPort {
			d.releasePort(old.hostPort)
		}
	}
	succeed("done")
}

func (d *Deployer) discardContainer(id string, port, timeout int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = d.dk.ContainerStop(ctx, id, timeout)
	_ = d.dk.ContainerRemove(ctx, id, true)
	d.releasePort(port)
}

// --- reconcile on startup ---------------------------------------------------

// Reconcile aligns DB state with what actually runs: interrupted jobs are
// marked failed, orphaned containers (e.g. crash mid-canary) are removed,
// and a lost "current" container reference is re-adopted from docker labels.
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
		curID := ""
		if s.CurrentContainer != "" {
			if ins, err := d.dk.ContainerInspect(ctx, s.CurrentContainer); err == nil && ins.State.Running {
				curID = ins.ID
			}
		}
		if curID == "" {
			var best *docker.ContainerSummary
			for i := range containers {
				c := &containers[i]
				if c.State != "running" {
					continue
				}
				if best == nil || c.Created > best.Created {
					best = c
				}
			}
			if best != nil {
				if ref, err := d.inspectRef(ctx, best.ID); err == nil && ref.running {
					curID = best.ID
					_ = d.st.SetServiceCurrent(s.Name, curID, best.Image, ref.hostPort)
					d.log.Info("adopted running container", "service", s.Name, "container", curID)
					s.CurrentContainer = curID
					s.CurrentPort = ref.hostPort
				}
			} else if s.CurrentContainer != "" {
				_ = d.st.SetServiceCurrent(s.Name, "", "", 0)
				s.CurrentContainer = ""
				s.CurrentPort = 0
			}
		}
		cleaned := false
		for _, c := range containers {
			if c.ID == curID {
				continue
			}
			d.log.Info("removing orphan container", "service", s.Name, "container", c.ID)
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_ = d.dk.ContainerStop(cctx, c.ID, 5)
			_ = d.dk.ContainerRemove(cctx, c.ID, true)
			cancel()
			cleaned = true
		}
		if curID != "" && cleaned {
			if ref, err := d.inspectRef(ctx, curID); err == nil && ref.running && ref.endpoint != "" {
				content := d.ng.RenderUpstream(s.Name, []nginx.Server{d.mkServer(ref.endpoint, d.effWeightNew(s))}, d.cfg.Defaults.Keepalive)
				if _, _, changed, werr := d.ng.WriteUpstream(s.Name, content); werr == nil && changed {
					if rerr := d.ng.Reload(ctx); rerr != nil {
						d.log.Warn("reconcile: nginx reload failed", "service", s.Name, "err", rerr)
					}
				}
			}
		}
	}
}

// --- views ------------------------------------------------------------------

type ServiceView struct {
	Name             string   `json:"name"`
	CurrentImage     string   `json:"current_image"`
	CurrentContainer string   `json:"current_container"`
	CurrentPort      int      `json:"current_port"`
	Endpoint         string   `json:"endpoint"`
	Running          bool     `json:"running"`
	ContainerPort    int      `json:"container_port"`
	HealthPath       string   `json:"health_path"`
	Env              []string `json:"env"`
	Volumes          []string `json:"volumes"`
	CanarySeconds    int      `json:"canary_seconds"`
	WeightNew        int      `json:"weight_new"`
	WeightOld        int      `json:"weight_old"`
	StopTimeout      int      `json:"stop_timeout"`
	UpdatedAt        string   `json:"updated_at"`
}

func (d *Deployer) ListServices(ctx context.Context) ([]ServiceView, error) {
	svcs, err := d.st.ListServices()
	if err != nil {
		return nil, err
	}
	out := make([]ServiceView, 0, len(svcs))
	for i := range svcs {
		s := &svcs[i]
		v := ServiceView{
			Name:             s.Name,
			CurrentImage:     s.CurrentImage,
			CurrentContainer: s.CurrentContainer,
			CurrentPort:      s.CurrentPort,
			ContainerPort:    s.ContainerPort,
			HealthPath:       d.effHealthPath(s),
			Env:              s.Env,
			Volumes:          s.Volumes,
			CanarySeconds:    d.effCanary(s),
			WeightNew:        d.effWeightNew(s),
			WeightOld:        d.effWeightOld(s),
			StopTimeout:      d.effStopTimeout(s),
			UpdatedAt:        s.UpdatedAt,
		}
		if v.ContainerPort == 0 {
			if d.cfg.Defaults.ContainerPort > 0 {
				v.ContainerPort = d.cfg.Defaults.ContainerPort
			} else {
				v.ContainerPort = 80
			}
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
			}
		}
		out = append(out, v)
	}
	return out, nil
}
