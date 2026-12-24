// Package compose parses a standard docker-compose file, applies the small
// dockroll-specific rewrite (primary service image/port/labels) and renders a
// per-slot compose file for `docker compose -p <project> up`.
package compose

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DockrollExt is the optional top-level x-dockroll block in a compose file.
type DockrollExt struct {
	Service       string `yaml:"service,omitempty"`
	Strategy      string `yaml:"strategy,omitempty"` // bluegreen (default) | singleton
	Port          *int   `yaml:"port,omitempty"`
	HealthPath    string `yaml:"health_path,omitempty"`
	CanarySeconds *int   `yaml:"canary_seconds,omitempty"`
	WeightNew     *int   `yaml:"weight_new,omitempty"`
	WeightOld     *int   `yaml:"weight_old,omitempty"`
	StopTimeout   *int   `yaml:"stop_timeout,omitempty"`
	// Validate is the command run in a throwaway container against the new
	// image before a singleton service replaces the running container
	// (default "nginx -t").
	Validate string `yaml:"validate,omitempty"`
}

type composeFile struct {
	Name     string              `yaml:"name,omitempty"`
	Version  string              `yaml:"version,omitempty"`
	Services map[string]*service `yaml:"services"`
	Volumes  map[string]any      `yaml:"volumes,omitempty"`
	Networks map[string]any      `yaml:"networks,omitempty"`
	Dockroll *DockrollExt        `yaml:"x-dockroll,omitempty"`
	Extra    map[string]any      `yaml:",inline"`
}

type service struct {
	Image         string         `yaml:"image,omitempty"`
	Build         any            `yaml:"build,omitempty"`
	Ports         []any          `yaml:"ports,omitempty"`
	Expose        []any          `yaml:"expose,omitempty"`
	ContainerName string         `yaml:"container_name,omitempty"`
	Labels        any            `yaml:"labels,omitempty"`
	Networks      any            `yaml:"networks,omitempty"`
	NetworkMode   string         `yaml:"network_mode,omitempty"`
	Extra         map[string]any `yaml:",inline"`
}

// Parsed is the result of parsing a compose file.
type Parsed struct {
	Primary    string      // name of the primary service
	Strategy   string      // "bluegreen" (default) or "singleton"
	Image      string      // primary service image as written in the compose file
	TargetPort int         // container port inferred from ports/expose (0 if none or ambiguous)
	Dockroll   DockrollExt // top-level x-dockroll block (zero value when absent)
}

// RenderInput describes the per-slot customisation applied to the compose file.
type RenderInput struct {
	SlotPort    int    // host port to publish on 127.0.0.1 (0 in container-network mode)
	SlotID      string // unique slot id used in labels and project naming
	Service     string // dockroll service name
	Image       string // overrides the primary service image when non-empty
	TargetPort  int    // container port to map SlotPort to (required, > 0)
	Network     string // when non-empty, attach the primary service to this existing network
	ProjectDir  string // working directory for relative paths; recorded in a label
	SpecHash    string // hash of source compose + image; recorded in a label
	ProjectName string // top-level compose project name written into the file
}

func parseFile(src []byte) (*composeFile, *Parsed, error) {
	f := &composeFile{}
	if err := yaml.Unmarshal(src, f); err != nil {
		return nil, nil, fmt.Errorf("invalid compose yaml: %w", err)
	}
	if len(f.Services) == 0 {
		return nil, nil, fmt.Errorf("compose has no services")
	}
	names := make([]string, 0, len(f.Services))
	for n := range f.Services {
		names = append(names, n)
	}
	sort.Strings(names)

	var xd DockrollExt
	if f.Dockroll != nil {
		xd = *f.Dockroll
	}

	primary := strings.TrimSpace(xd.Service)
	if primary != "" {
		if _, ok := f.Services[primary]; !ok {
			return nil, nil, fmt.Errorf("x-dockroll.service %q is not defined in services", primary)
		}
	} else if len(names) == 1 {
		primary = names[0]
	} else {
		return nil, nil, fmt.Errorf("multiple services (%s); set x-dockroll.service to pick the primary one", strings.Join(names, ", "))
	}

	for _, n := range names {
		s := f.Services[n]
		if s == nil {
			return nil, nil, fmt.Errorf("service %q is empty", n)
		}
		if s.Build != nil {
			return nil, nil, fmt.Errorf("service %q uses build; dockroll requires a prebuilt image: field", n)
		}
		if s.NetworkMode != "" {
			return nil, nil, fmt.Errorf("service %q uses network_mode, which is not supported", n)
		}
		if n != primary && len(s.Ports) > 0 {
			return nil, nil, fmt.Errorf("service %q publishes host ports; only the primary service may, remove its ports", n)
		}
		if s.Image == "" && n != primary {
			return nil, nil, fmt.Errorf("service %q has no image", n)
		}
	}

	strategy := strings.ToLower(strings.TrimSpace(xd.Strategy))
	if strategy == "" {
		strategy = "bluegreen"
	}
	switch strategy {
	case "bluegreen", "singleton":
	default:
		return nil, nil, fmt.Errorf("x-dockroll.strategy %q is not supported (want bluegreen or singleton)", xd.Strategy)
	}

	ps := f.Services[primary]
	target := 0
	if strategy == "singleton" {
		// Singleton keeps the original ports; the target port is optional and
		// only used for labels/labels-based checks.
		if t, terr := inferTargetPort(ps); terr == nil {
			target = t
		}
	} else {
		var err error
		target, err = inferTargetPort(ps)
		if err != nil {
			return nil, nil, fmt.Errorf("primary service %q: %w", primary, err)
		}
	}

	parsed := &Parsed{
		Primary:    primary,
		Strategy:   strategy,
		Image:      ps.Image,
		TargetPort: target,
		Dockroll:   xd,
	}
	return f, parsed, nil
}

// Parse validates the compose structure and extracts the primary service, the
// inferred target port and the x-dockroll extension.
func Parse(src []byte) (*Parsed, error) {
	_, p, err := parseFile(src)
	return p, err
}

// inferTargetPort returns the unique container port declared in ports (or
// expose when ports is empty). Returns 0 when none or ambiguous.
func inferTargetPort(s *service) (int, error) {
	if len(s.Ports) > 0 {
		ports, err := containerPorts(s.Ports)
		if err != nil {
			return 0, err
		}
		uniq := uniqInts(ports)
		if len(uniq) == 1 {
			return uniq[0], nil
		}
		return 0, nil
	}
	if len(s.Expose) > 0 {
		ports, err := containerPorts(s.Expose)
		if err != nil {
			return 0, err
		}
		uniq := uniqInts(ports)
		if len(uniq) == 1 {
			return uniq[0], nil
		}
	}
	return 0, nil
}

func uniqInts(in []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// containerPorts extracts container-side ports from a compose ports/expose list.
func containerPorts(list []any) ([]int, error) {
	var out []int
	for _, item := range list {
		switch v := item.(type) {
		case int:
			if err := validPort(v); err != nil {
				return nil, err
			}
			out = append(out, v)
		case string:
			n, err := parseShortPort(v)
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		case map[string]any:
			t, ok := v["target"]
			if !ok {
				return nil, fmt.Errorf("ports entry missing target: %v", v)
			}
			n, err := toPort(t)
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		default:
			return nil, fmt.Errorf("unsupported ports entry: %v", item)
		}
	}
	return out, nil
}

func toPort(v any) (int, error) {
	switch t := v.(type) {
	case int:
		if err := validPort(t); err != nil {
			return 0, err
		}
		return t, nil
	case string:
		return parseShortPort(t)
	default:
		return 0, fmt.Errorf("unsupported port value: %v", v)
	}
}

func validPort(p int) error {
	if p <= 0 || p > 65535 {
		return fmt.Errorf("port %d out of range", p)
	}
	return nil
}

// parseShortPort parses forms like "80", "8080:80", "127.0.0.1:8080:80",
// "[::1]:8080:80/tcp" and returns the container-side port.
func parseShortPort(s string) (int, error) {
	orig := s
	s = strings.TrimSpace(s)
	if strings.Contains(s, "$") || strings.Contains(s, "{") {
		return 0, fmt.Errorf("port %q uses variable interpolation; use a literal port or x-dockroll.port", orig)
	}
	if i := strings.Index(s, "/"); i >= 0 {
		s = s[:i]
	}
	if strings.Contains(s, "-") {
		return 0, fmt.Errorf("port range %q is not supported", orig)
	}
	last := s
	if i := strings.LastIndex(s, ":"); i >= 0 {
		last = s[i+1:]
	}
	last = strings.TrimSpace(last)
	if last == "" {
		return 0, fmt.Errorf("invalid port %q", orig)
	}
	n, err := strconv.Atoi(last)
	if err != nil || validPort(n) != nil {
		return 0, fmt.Errorf("invalid port %q", orig)
	}
	return n, nil
}

func normalizeExpose(list []any, extra []int) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, item := range list {
		switch v := item.(type) {
		case int:
			if err := validPort(v); err != nil {
				return nil, err
			}
			add(strconv.Itoa(v))
		case string:
			// validate the port part, keep the original protocol suffix
			s := strings.TrimSpace(v)
			if _, err := parseShortPort(s); err != nil {
				return nil, err
			}
			add(s)
		default:
			return nil, fmt.Errorf("unsupported expose entry: %v", item)
		}
	}
	for _, p := range extra {
		add(strconv.Itoa(p))
	}
	return out, nil
}

func normalizeLabels(v any) (map[string]string, error) {
	out := map[string]string{}
	switch t := v.(type) {
	case nil:
		return out, nil
	case map[string]any:
		for k, val := range t {
			out[k] = fmt.Sprint(val)
		}
	case map[string]string:
		for k, val := range t {
			out[k] = val
		}
	case []any:
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("unsupported labels entry: %v", item)
			}
			k, val, found := strings.Cut(s, "=")
			if !found {
				out[k] = ""
			} else {
				out[k] = val
			}
		}
	default:
		return nil, fmt.Errorf("unsupported labels value: %v", v)
	}
	return out, nil
}

func normalizeNetworks(v any) (map[string]any, error) {
	switch t := v.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		out := map[string]any{}
		for k, val := range t {
			out[k] = val
		}
		return out, nil
	case []any:
		out := map[string]any{}
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("unsupported networks entry: %v", item)
			}
			out[s] = nil
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported networks value: %v", v)
	}
}

// Render parses src and returns a per-slot compose file. Only the primary
// service's image/ports/container_name/labels are touched (plus an external
// network when Network is set); everything else is kept as written.
func Render(src []byte, in RenderInput) ([]byte, error) {
	if in.SlotID == "" {
		return nil, fmt.Errorf("slot id is required")
	}
	f, parsed, err := parseFile(src)
	if err != nil {
		return nil, err
	}
	singleton := parsed.Strategy == "singleton"
	if !singleton && in.TargetPort <= 0 {
		return nil, fmt.Errorf("target port is not resolved; set x-dockroll.port")
	}
	primaryName := parsed.Primary
	primary := f.Services[primaryName]

	if in.Image != "" {
		primary.Image = in.Image
	}
	if primary.Image == "" {
		return nil, fmt.Errorf("primary service %q has no image; pass an image or set it in the compose file", primaryName)
	}

	slotPort := 0
	if in.SlotPort > 0 && !singleton {
		slotPort = in.SlotPort
	}

	if singleton {
		// Singleton services keep their original ports, container_name and
		// networks: there is exactly one instance and no slot switching.
	} else {
		// Validate container port lists before rewriting.
		portNums, err := containerPorts(primary.Ports)
		if err != nil {
			return nil, fmt.Errorf("primary service %q ports: %w", primaryName, err)
		}
		expose, err := normalizeExpose(primary.Expose, portNums)
		if err != nil {
			return nil, fmt.Errorf("primary service %q expose: %w", primaryName, err)
		}

		// Rewrite the primary service: host bindings move to expose, only the
		// dockroll-allocated loopback port remains in ports.
		primary.Ports = nil
		if len(expose) > 0 {
			primary.Expose = make([]any, len(expose))
			for i, e := range expose {
				primary.Expose[i] = e
			}
		}
		if slotPort > 0 {
			primary.Ports = []any{fmt.Sprintf("127.0.0.1:%d:%d", slotPort, in.TargetPort)}
		}

		// container_name is not unique across slots.
		for _, s := range f.Services {
			s.ContainerName = ""
		}
	}

	// Labels: all services get service+slot; the primary gets routing metadata.
	for n, s := range f.Services {
		labels, err := normalizeLabels(s.Labels)
		if err != nil {
			return nil, fmt.Errorf("service %q labels: %w", n, err)
		}
		labels["dockroll.service"] = in.Service
		labels["dockroll.slot"] = in.SlotID
		labels["dockroll.strategy"] = parsed.Strategy
		if n == primaryName {
			labels["dockroll.primary"] = "true"
			if in.TargetPort > 0 {
				labels["dockroll.containerport"] = strconv.Itoa(in.TargetPort)
			}
			if slotPort > 0 {
				labels["dockroll.port"] = strconv.Itoa(slotPort)
			}
			if in.SpecHash != "" {
				labels["dockroll.spechash"] = in.SpecHash
			}
			if in.ProjectDir != "" {
				labels["dockroll.projectdir"] = in.ProjectDir
			}
		}
		s.Labels = labels
	}

	if in.ProjectName != "" {
		f.Name = in.ProjectName
	}

	// Attach the primary service to an existing docker network when needed.
	if in.Network != "" {
		nets, err := normalizeNetworks(primary.Networks)
		if err != nil {
			return nil, fmt.Errorf("primary service %q networks: %w", primaryName, err)
		}
		if _, ok := nets[in.Network]; !ok {
			nets[in.Network] = nil
		}
		primary.Networks = nets
		if f.Networks == nil {
			f.Networks = map[string]any{}
		}
		f.Networks[in.Network] = map[string]any{"external": true}
	}

	var buf bytes.Buffer
	buf.WriteString(renderHeader(in))
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(f); err != nil {
		return nil, fmt.Errorf("encode rendered compose: %w", err)
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

// renderHeader explains the generated file: the project name lets `docker
// compose` commands run straight from the slot directory, while the project
// directory records where relative paths and .env resolve from.
func renderHeader(in RenderInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by dockroll for service %s (slot %s); rewritten on every deploy.\n", in.Service, in.SlotID)
	if in.ProjectName != "" {
		fmt.Fprintf(&b, "# Compose project: %s\n", in.ProjectName)
	}
	if in.ProjectDir != "" {
		fmt.Fprintf(&b, "# Project directory (relative paths, .env): %s\n", in.ProjectDir)
	}
	b.WriteString("# Manage this slot from here, e.g. docker compose ps | logs -f | down.\n")
	if in.ProjectDir != "" {
		fmt.Fprintf(&b, "# To bring it up manually, add: --project-directory %s\n", in.ProjectDir)
	}
	return b.String()
}
