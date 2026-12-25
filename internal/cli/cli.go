// Package cli implements the dockroll management subcommands. They talk to the
// local daemon over the control socket (or over SSH with --host); an explicit
// TCP --url is loopback-only.
package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/upgrader"
)

// pollInterval is the job polling interval for `deploy --wait`.
var pollInterval = time.Second

const usageText = `dockroll - zero-downtime deployment daemon for single-host Docker

Usage:
  dockroll deploy <name> [flags]      trigger a deployment (pull, health check, canary, cut over)
  dockroll services [flags]           list services
  dockroll status <name> [flags]      show one service
  dockroll job <job-id> [flags]       show deployment progress
  dockroll logs <name> [flags]        show logs of the current slot
  dockroll nginx reload [flags]       validate and reload nginx (shared lock with deploys)
  dockroll nginx push <site> <dir>    upload conf/ + static/ as a new release, validate, reload, check
  dockroll nginx rollback <site>      switch the site back to the previous release
  dockroll nginx status               list sites with current/previous releases
  dockroll nginx secret put <name>    store a secret read from stdin (0600, never logged)
  dockroll upgrade [flags]            replace the binaries with the latest release, then offer to restart
  dockroll serve [flags]              start the daemon (dispatches to dockroll-agent serve)
  dockroll agent [args]               run dockroll-agent directly (plugin dispatch)
  dockroll version                    print the version
  dockroll help                       show this help

Common flags (deploy/services/status/job/logs):
  --config <path>   config file (default /etc/dockroll/config.yaml); resolves the socket or URL
  --url <url>       TCP daemon base URL (loopback only; overrides the default control-socket connection)
  --host <target>   remote daemon over SSH (user@host); the remote dockroll-agent relay
                    pipes HTTP to the control socket
  --json            print raw JSON instead of a table (deploy/services/status/job/nginx push|rollback|status)

Deploy flags:
  --image <ref>      image for the primary service (required unless --compose supplies one)
  --compose <path>   compose file to store and deploy ("-" reads stdin); optional on later deploys
  --workdir <dir>    absolute directory where relative paths and .env resolve
  --wait             follow the job until it finishes; exits 1 on failure
  --wait-timeout <d> maximum time to wait with --wait (default 15m)

Logs flags:
  --full             show the full operation log (dockroll.log) instead of deploy.log
  -n <lines>         print the last N lines (default 50, 0 for everything)
  -f                 follow the log as it grows

Upgrade flags:
  --config <path>    config file used to locate the daemon for the post-restart health check
  --url <url>        daemon base URL override for the health check
`

// Run executes a management subcommand and returns the process exit code.
func Run(args []string, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		Usage(stderr)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help", "-help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "version", "--version", "-version":
		fmt.Fprintf(stdout, "dockroll %s\n", version)
		return 0
	case "deploy":
		return cmdDeploy(args[1:], stdin, stdout, stderr)
	case "services":
		return cmdServices(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "job":
		return cmdJob(args[1:], stdout, stderr)
	case "logs":
		return cmdLogs(args[1:], stdout, stderr)
	case "nginx":
		return cmdNginx(args[1:], stdin, stdout, stderr)
	case "upgrade":
		return cmdUpgrade(args[1:], version, stdout, stderr)
	case "serve":
		return RunAgent(append([]string{"serve"}, args[1:]...), stdin, stdout, stderr)
	case "agent":
		return RunAgent(args[1:], stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "dockroll: unknown command %q\n\n", args[0])
		Usage(stderr)
		return 2
	}
}

// Usage writes the top-level help text.
func Usage(w io.Writer) {
	fmt.Fprint(w, usageText)
}

// --- HTTP client -------------------------------------------------------------

type apiClient struct {
	base string
	hc   *http.Client
}

func newAPIClient(cfgPath, rawURL, host string) (*apiClient, error) {
	cfg, err := config.Load(cfgPath, config.Overrides{})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if h := strings.TrimSpace(host); h != "" {
		// SSH is the transport and the authentication; the dummy base is only
		// used to build request URLs, the dialer ignores it.
		return &apiClient{base: "http://dockroll.internal", hc: newSSHHTTPClient(h, os.Stderr)}, nil
	}
	// Local default: use the control socket when no TCP endpoint was requested.
	// The socket is gated by its file permissions (0660 root:dockroll).
	if strings.TrimSpace(rawURL) == "" {
		if sp := strings.TrimSpace(cfg.ControlSocket); sp != "" &&
			!strings.EqualFold(sp, "off") && !strings.EqualFold(sp, "none") {
			if fi, serr := os.Stat(sp); serr == nil && fi.Mode()&os.ModeSocket != 0 {
				return &apiClient{base: "http://dockroll.internal", hc: newUnixHTTPClient(sp)}, nil
			}
		}
	}
	base := strings.TrimSpace(rawURL)
	if base == "" {
		base = "http://" + config.LoopbackAddr(cfg.Listen)
	} else if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	base = strings.TrimRight(base, "/")
	if err := config.ValidateURL(base); err != nil {
		return nil, err
	}
	return &apiClient{base: base, hc: &http.Client{Timeout: 30 * time.Second}}, nil
}

// newUnixHTTPClient returns an HTTP client that dials the daemon control
// socket. The base URL is a dummy; only the path of each request matters.
func newUnixHTTPClient(socketPath string) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
		MaxIdleConns:       1,
		IdleConnTimeout:    30 * time.Second,
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

func (c *apiClient) do(method, path string, body []byte, contentType string) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// doStream sends a streaming request body (uploads) without the default 30s
// client timeout, so large pushes are not cut off mid-transfer.
func (c *apiClient) doStream(method, path, contentType string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	hc := *c.hc
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

func apiError(status int, body []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return fmt.Errorf("%s (HTTP %d)", e.Error, status)
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Errorf("%s (HTTP %d)", msg, status)
}

// --- shared flag handling ----------------------------------------------------

// splitArgs separates flags from positional arguments so flags may appear
// anywhere on the command line (the standard flag package stops at the first
// positional argument).
func splitArgs(fs *flag.FlagSet, args []string) (flagArgs, positional []string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			name := strings.TrimLeft(a, "-")
			hasValue := false
			if j := strings.IndexByte(name, '='); j >= 0 {
				name = name[:j]
				hasValue = true
			}
			f := fs.Lookup(name)
			flagArgs = append(flagArgs, a)
			if f != nil && !isBoolFlag(f) && !hasValue {
				if i+1 >= len(args) {
					return nil, nil, fmt.Errorf("flag needs an argument: %s", a)
				}
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		positional = append(positional, a)
	}
	return flagArgs, positional, nil
}

func isBoolFlag(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// parseFlags parses args (flags may be interleaved with positionals) and
// returns the positional arguments. errHelp is reported separately so callers
// can return exit code 0 for -h/--help.
func parseFlags(fs *flag.FlagSet, args []string) (positional []string, errHelp bool, err error) {
	flagArgs, pos, serr := splitArgs(fs, args)
	if serr != nil {
		return nil, false, serr
	}
	if perr := fs.Parse(flagArgs); perr != nil {
		if errors.Is(perr, flag.ErrHelp) {
			return nil, true, nil
		}
		return nil, false, perr
	}
	return pos, false, nil
}

func addCommonFlags(fs *flag.FlagSet) (cfgPath, rawURL, host *string) {
	cfgPath = fs.String("config", config.DefaultConfigPath, "config file path")
	rawURL = fs.String("url", "", "TCP daemon base URL (loopback only; overrides the control socket)")
	host = fs.String("host", "", "remote daemon over SSH (user@host)")
	return cfgPath, rawURL, host
}

func fail(w io.Writer, format string, args ...any) int {
	fmt.Fprintf(w, "dockroll: "+format+"\n", args...)
	return 1
}

func printJSON(w io.Writer, raw []byte) error {
	var buf bytes.Buffer
	if err := json.Indent(&buf, bytes.TrimSpace(raw), "", "  "); err != nil {
		_, werr := w.Write(raw)
		return werr
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

// --- payload types -----------------------------------------------------------

type serviceInfo struct {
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

type serviceList struct {
	Services []serviceInfo `json:"services"`
}

type jobInfo struct {
	ID         string `json:"job_id"`
	Service    string `json:"service"`
	Image      string `json:"image"`
	Status     string `json:"status"`
	Step       string `json:"step"`
	Error      string `json:"error"`
	CreatedAt  string `json:"created_at"`
	FinishedAt string `json:"finished_at"`
}

func (c *apiClient) services() ([]serviceInfo, []byte, error) {
	status, body, err := c.do(http.MethodGet, "/internal/services", nil, "")
	if err != nil {
		return nil, nil, err
	}
	if status != http.StatusOK {
		return nil, nil, apiError(status, body)
	}
	var list serviceList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, nil, fmt.Errorf("decode services: %w", err)
	}
	return list.Services, body, nil
}

// errEndpointUnsupported means the daemon predates GET /internal/active.
var errEndpointUnsupported = errors.New("daemon does not expose /internal/active")

// active returns deployments that are queued or running.
func (c *apiClient) active() ([]jobInfo, error) {
	status, body, err := c.do(http.MethodGet, "/internal/active", nil, "")
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errEndpointUnsupported
	}
	if status != http.StatusOK {
		return nil, apiError(status, body)
	}
	var list struct {
		Active []jobInfo `json:"active"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decode active deployments: %w", err)
	}
	return list.Active, nil
}

func (c *apiClient) job(id string) (*jobInfo, []byte, error) {
	status, body, err := c.do(http.MethodGet, "/internal/jobs/"+id, nil, "")
	if err != nil {
		return nil, nil, err
	}
	if status != http.StatusOK {
		return nil, nil, apiError(status, body)
	}
	var j jobInfo
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, nil, fmt.Errorf("decode job: %w", err)
	}
	return &j, body, nil
}

// --- deploy ------------------------------------------------------------------

func cmdDeploy(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	image := fs.String("image", "", "image for the primary service")
	composePath := fs.String("compose", "", "compose file path, or - for stdin")
	workdir := fs.String("workdir", "", "absolute project directory")
	wait := fs.Bool("wait", false, "wait for the job to finish")
	waitTimeout := fs.Duration("wait-timeout", 15*time.Minute, "maximum time to wait with --wait")
	asJSON := fs.Bool("json", false, "print raw JSON")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, "usage: dockroll deploy <name> [--image <ref>] [--compose <file>] [--workdir <dir>] [--wait]")
	}
	name := pos[0]

	payload := map[string]string{"name": name}
	if strings.TrimSpace(*image) != "" {
		payload["image"] = *image
	}
	if strings.TrimSpace(*workdir) != "" {
		payload["workdir"] = *workdir
	}
	if *composePath != "" {
		var data []byte
		if *composePath == "-" {
			data, err = io.ReadAll(stdin)
		} else {
			data, err = os.ReadFile(*composePath)
		}
		if err != nil {
			return fail(stderr, "read compose: %v", err)
		}
		payload["compose"] = string(data)
	}
	if _, hasCompose := payload["compose"]; payload["image"] == "" && !hasCompose {
		return fail(stderr, "either --image or --compose is required")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fail(stderr, "encode request: %v", err)
	}

	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	status, respBody, err := client.do(http.MethodPost, "/internal/deploy", body, "application/json")
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusAccepted {
		return fail(stderr, "%v", apiError(status, respBody))
	}
	var accepted struct {
		JobID   string `json:"job_id"`
		Service string `json:"service"`
		Image   string `json:"image"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(respBody, &accepted); err != nil || accepted.JobID == "" {
		return fail(stderr, "unexpected response from daemon: %s", strings.TrimSpace(string(respBody)))
	}

	if !*wait {
		if *asJSON {
			if err := printJSON(stdout, respBody); err != nil {
				return fail(stderr, "write output: %v", err)
			}
			return 0
		}
		fmt.Fprintf(stdout, "job %s accepted for service %s\n", accepted.JobID, name)
		return 0
	}

	if !*asJSON {
		fmt.Fprintf(stdout, "job %s started for service %s\n", accepted.JobID, name)
	}
	deadline := time.Now().Add(*waitTimeout)
	lastStep := ""
	for {
		j, raw, err := client.job(accepted.JobID)
		if err != nil {
			return fail(stderr, "poll job: %v", err)
		}
		if !*asJSON && j.Step != lastStep {
			fmt.Fprintf(stdout, "  step: %s\n", j.Step)
			lastStep = j.Step
		}
		switch j.Status {
		case "succeeded":
			if *asJSON {
				if err := printJSON(stdout, raw); err != nil {
					return fail(stderr, "write output: %v", err)
				}
			} else {
				fmt.Fprintf(stdout, "succeeded (%s)\n", j.Step)
			}
			return 0
		case "failed":
			if *asJSON {
				_ = printJSON(stdout, raw)
			}
			return fail(stderr, "deployment failed at step %s: %s", j.Step, j.Error)
		}
		if time.Now().After(deadline) {
			return fail(stderr, "timed out after %s waiting for job %s (status %s at step %s)", *waitTimeout, j.ID, j.Status, j.Step)
		}
		time.Sleep(pollInterval)
	}
}

// --- services ----------------------------------------------------------------

func cmdServices(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll services", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "usage: dockroll services [--json]")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	list, raw, err := client.services()
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if *asJSON {
		if err := printJSON(stdout, raw); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no services")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTRATEGY\tIMAGE\tENDPOINT\tRUNNING\tPORT\tCANARY\tUPDATED")
	for _, s := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%ds\t%s\n",
			s.Name,
			dash(s.Strategy),
			dash(s.CurrentImage),
			dash(s.Endpoint),
			yesNo(s.Running),
			portOrDash(s.CurrentPort),
			s.CanarySeconds,
			localTime(s.UpdatedAt),
		)
	}
	if err := tw.Flush(); err != nil {
		return fail(stderr, "write output: %v", err)
	}
	return 0
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// localTime renders a stored RFC3339 UTC timestamp in the viewer's local time
// zone, matching the timezone used in deployment logs. Unparseable values are
// returned as-is.
func localTime(s string) string {
	if s == "" {
		return "-"
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func portOrDash(p int) string {
	if p <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d", p)
}

// --- status ------------------------------------------------------------------

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, "usage: dockroll status <name> [--json]")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	list, _, err := client.services()
	if err != nil {
		return fail(stderr, "%v", err)
	}
	var found *serviceInfo
	for i := range list {
		if list[i].Name == pos[0] {
			found = &list[i]
			break
		}
	}
	if found == nil {
		return fail(stderr, "service %q not found", pos[0])
	}
	if *asJSON {
		data, err := json.Marshal(found)
		if err != nil {
			return fail(stderr, "encode output: %v", err)
		}
		if err := printJSON(stdout, data); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	rows := [][2]string{
		{"name", found.Name},
		{"strategy", dash(found.Strategy)},
		{"current_image", found.CurrentImage},
		{"current_container", found.CurrentContainer},
		{"current_port", portOrDash(found.CurrentPort)},
		{"endpoint", found.Endpoint},
		{"running", yesNo(found.Running)},
		{"slot", found.Slot},
		{"slot_dir", found.SlotDir},
		{"container_port", fmt.Sprintf("%d", found.ContainerPort)},
		{"health_path", found.HealthPath},
		{"workdir", found.Workdir},
		{"canary_seconds", fmt.Sprintf("%d", found.CanarySeconds)},
		{"weight_new", fmt.Sprintf("%d", found.WeightNew)},
		{"weight_old", fmt.Sprintf("%d", found.WeightOld)},
		{"stop_timeout", fmt.Sprintf("%d", found.StopTimeout)},
		{"updated_at", localTime(found.UpdatedAt)},
	}
	for _, r := range rows {
		fmt.Fprintf(tw, "%s:\t%s\n", r[0], r[1])
	}
	if err := tw.Flush(); err != nil {
		return fail(stderr, "write output: %v", err)
	}
	return 0
}

// --- job ---------------------------------------------------------------------

func cmdJob(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll job", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, "usage: dockroll job <job-id> [--json]")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	j, raw, err := client.job(pos[0])
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if *asJSON {
		if err := printJSON(stdout, raw); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "job_id:\t%s\n", j.ID)
	fmt.Fprintf(tw, "service:\t%s\n", j.Service)
	fmt.Fprintf(tw, "image:\t%s\n", j.Image)
	fmt.Fprintf(tw, "status:\t%s\n", j.Status)
	fmt.Fprintf(tw, "step:\t%s\n", j.Step)
	if j.Error != "" {
		fmt.Fprintf(tw, "error:\t%s\n", j.Error)
	}
	fmt.Fprintf(tw, "created_at:\t%s\n", localTime(j.CreatedAt))
	if j.FinishedAt != "" {
		fmt.Fprintf(tw, "finished_at:\t%s\n", localTime(j.FinishedAt))
	}
	if err := tw.Flush(); err != nil {
		return fail(stderr, "write output: %v", err)
	}
	return 0
}

// --- logs --------------------------------------------------------------------

func cmdLogs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	full := fs.Bool("full", false, "show dockroll.log (full operation log)")
	lines := fs.Int("n", 50, "number of lines from the end (0 for all)")
	follow := fs.Bool("f", false, "follow the log")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, "usage: dockroll logs <name> [--full] [-n lines] [-f]")
	}
	if strings.TrimSpace(*host) != "" {
		return fail(stderr, "logs reads slot files on the daemon host; run it there without --host")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	list, _, err := client.services()
	if err != nil {
		return fail(stderr, "%v", err)
	}
	var found *serviceInfo
	for i := range list {
		if list[i].Name == pos[0] {
			found = &list[i]
			break
		}
	}
	if found == nil {
		return fail(stderr, "service %q not found", pos[0])
	}
	if found.SlotDir == "" {
		return fail(stderr, "service %q has no current slot directory yet", pos[0])
	}
	fileName := "deploy.log"
	if *full {
		fileName = "dockroll.log"
	}
	path := filepath.Join(found.SlotDir, fileName)
	if err := tailFile(path, *lines, stdout); err != nil {
		return fail(stderr, "%v", err)
	}
	if !*follow {
		return 0
	}
	return followFile(path, stdout, stderr)
}

// tailFile writes the last n lines of path to w (n <= 0 means the whole file).
func tailFile(path string, n int, w io.Writer) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	if n <= 0 {
		_, err = w.Write(data)
		return err
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, line := range lines {
		fmt.Fprintln(w, strings.TrimSuffix(line, "\r"))
	}
	return nil
}

// followFile prints data appended to path until the process is interrupted.
// A shrunk file (rotation/truncation) is read again from the start.
func followFile(path string, stdout, stderr io.Writer) int {
	fi, err := os.Stat(path)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	offset := fi.Size()
	for {
		time.Sleep(300 * time.Millisecond)
		fi, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fail(stderr, "%v", err)
		}
		if fi.Size() < offset {
			offset = 0
		}
		if fi.Size() == offset {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		if _, err := f.Seek(offset, io.SeekStart); err == nil {
			n, _ := io.Copy(stdout, f)
			offset += n
		}
		_ = f.Close()
	}
}

// --- upgrade -----------------------------------------------------------------

// Hooks kept as variables so tests can exercise the restart flow without
// systemd, a TTY, or network access.
var (
	upgradeBinaryPath = upgrader.DefaultBinaryPath
	upgradeRun        = upgrader.Run
	upgradeActive     = systemdServiceActive
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, error) { return c.active() }
	upgradePrompt     = promptTTY
	upgradeRestart    = restartSystemdService
	upgradeWait       = waitServiceVersion
)

const serviceUnit = "dockroll"

func cmdUpgrade(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultConfigPath, "config file path")
	rawURL := fs.String("url", "", "daemon base URL for the health check")
	target := fs.String("version", "", "release tag to install (default latest)")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "usage: dockroll upgrade [--version <tag>]")
	}

	binPath := upgradeBinaryPath
	dir := filepath.Dir(binPath)
	if err := probeWritableDir(dir); err != nil {
		return fail(stderr, "cannot write %s: %v (run with sudo: sudo dockroll upgrade)", dir, err)
	}
	client, err := newAPIClient(*cfgPath, *rawURL, "")
	if err != nil {
		return fail(stderr, "%v", err)
	}

	res, err := upgradeRun(context.Background(), upgrader.Options{
		CurrentVersion: version,
		Tag:            *target,
		BinaryPath:     binPath,
		AgentPath:      filepath.Join(filepath.Dir(binPath), "dockroll-agent"),
	})
	if err != nil {
		return fail(stderr, "upgrade failed: %v", err)
	}
	if !res.Updated {
		fmt.Fprintf(stdout, "already up to date (%s)\n", res.NewVersion)
		return 0
	}
	fmt.Fprintf(stdout, "upgraded %s -> %s (%s)\n", res.OldVersion, res.NewVersion, res.Path)

	if !upgradeActive() {
		if _, lerr := exec.LookPath("systemctl"); lerr == nil {
			fmt.Fprintln(stdout, "dockroll service is not active; start it with: systemctl start dockroll")
		} else {
			fmt.Fprintln(stdout, "no systemd here; restart the daemon manually if it is running")
		}
		return 0
	}
	jobs, aerr := upgradeActiveJobs(client)
	if aerr != nil && !errors.Is(aerr, errEndpointUnsupported) {
		return fail(stderr, "cannot query active deployments: %v (not restarting automatically; run: systemctl restart dockroll)", aerr)
	}
	if len(jobs) > 0 {
		if err := upgrader.MarkRestartPending(binPath); err != nil {
			return fail(stderr, "binary upgraded to %s, but writing the restart marker failed: %v (run: systemctl restart dockroll)", res.NewVersion, err)
		}
		fmt.Fprintln(stdout, "deployment(s) still running; the upgrade will be applied automatically:")
		for _, j := range jobs {
			fmt.Fprintf(stdout, "  job %s service=%s step=%s\n", dash(j.ID), dash(j.Service), dash(j.Step))
		}
		fmt.Fprintln(stdout, "dockroll will stop accepting new deployments, restart after they finish and run the new binary")
		return 0
	}
	if errors.Is(aerr, errEndpointUnsupported) {
		fmt.Fprintln(stderr, "note: running daemon does not expose active deployments; cannot defer restart")
	}

	yes, ok := upgradePrompt("Restart dockroll now? This interrupts any deployment in progress.")
	if !ok {
		fmt.Fprintln(stdout, "no terminal for confirmation; restart manually: systemctl restart dockroll")
		return 0
	}
	if !yes {
		fmt.Fprintln(stdout, "not restarted; apply the upgrade with: systemctl restart dockroll")
		return 0
	}
	if err := upgradeRestart(); err != nil {
		return fail(stderr, "binary upgraded to %s, but restarting dockroll failed: %v (check: journalctl -u dockroll)", res.NewVersion, err)
	}
	if err := upgradeWait(context.Background(), client, res.NewVersion, 15*time.Second); err != nil {
		return fail(stderr, "service restarted, but %v (check: journalctl -u dockroll)", err)
	}
	fmt.Fprintf(stdout, "service restarted; running %s\n", res.NewVersion)
	return 0
}

// probeWritableDir fails early (before downloading) when the target directory
// cannot be written, e.g. running without root.
func probeWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".dockroll-upgrade-test-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func systemdServiceActive() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return exec.Command("systemctl", "is-active", "--quiet", serviceUnit).Run() == nil
}

func restartSystemdService() error {
	out, err := exec.Command("systemctl", "restart", serviceUnit).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%v: %s", err, msg)
		}
		return err
	}
	return nil
}

// promptTTY asks a yes/no question on /dev/tty; ok is false when no terminal
// is available (piped/unsupervised runs).
func promptTTY(question string) (yes, ok bool) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false, false
	}
	defer tty.Close()
	fmt.Fprintf(tty, "%s [y/N] ", question)
	line, err := bufio.NewReader(tty).ReadString('\n')
	if err != nil {
		return false, true
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, true
	}
	return false, true
}

// waitServiceVersion polls /healthz until the daemon reports the new version.
func waitServiceVersion(ctx context.Context, client *apiClient, want string, timeout time.Duration) error {
	base := strings.TrimRight(client.base, "/")
	deadline := time.Now().Add(timeout)
	// Reuse the client's transport so this also works over the control socket
	// (the Unix dialer ignores the placeholder host in base).
	hc := *client.hc
	hc.Timeout = time.Second
	last := "no response"
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
		if err == nil {
			resp, derr := hc.Do(req)
			if derr == nil {
				data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
				_ = resp.Body.Close()
				var body struct {
					Status  string `json:"status"`
					Version string `json:"version"`
				}
				if resp.StatusCode == http.StatusOK && json.Unmarshal(data, &body) == nil && body.Status == "ok" {
					if body.Version == want {
						return nil
					}
					last = fmt.Sprintf("version %q", body.Version)
				} else {
					last = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
			} else {
				last = derr.Error()
			}
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("health check did not report version %s within %s (last: %s)", want, timeout, last)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// --- nginx -------------------------------------------------------------------

func cmdNginx(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return fail(stderr, "usage: dockroll nginx <reload|push|rollback|status|secret> [flags]")
	}
	switch args[0] {
	case "reload":
		return cmdNginxReload(args[1:], stdout, stderr)
	case "push":
		return cmdNginxPush(args[1:], stdout, stderr)
	case "rollback":
		return cmdNginxRollback(args[1:], stdout, stderr)
	case "status":
		return cmdNginxStatus(args[1:], stdout, stderr)
	case "secret":
		return cmdNginxSecret(args[1:], stdin, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "usage: dockroll nginx <reload|push <site> <dir>|rollback <site>|status|secret put <name>> [flags]")
		return 0
	default:
		return fail(stderr, "unknown nginx subcommand %q", args[0])
	}
}

func cmdNginxReload(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx reload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "usage: dockroll nginx reload")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	status, body, err := client.do(http.MethodPost, "/internal/nginx/reload", nil, "")
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, body))
	}
	fmt.Fprintln(stdout, "nginx validated and reloaded")
	return 0
}

// stringList collects repeatable string flags (e.g. --check).
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type siteResult struct {
	Site     string   `json:"site"`
	Release  string   `json:"release"`
	Previous string   `json:"previous"`
	Changed  bool     `json:"changed"`
	Reloaded bool     `json:"reloaded"`
	Checks   []string `json:"checks"`
}

func printSiteResult(w io.Writer, r *siteResult, asJSON bool, raw []byte) error {
	if asJSON {
		return printJSON(w, raw)
	}
	fmt.Fprintf(w, "site %s: release %s", r.Site, r.Release)
	if !r.Changed {
		fmt.Fprint(w, " (unchanged)")
	}
	if r.Previous != "" {
		fmt.Fprintf(w, " previous=%s", r.Previous)
	}
	fmt.Fprintf(w, " reloaded=%s\n", yesNo(r.Reloaded))
	return nil
}

// buildSiteArchive packs dir into a temporary .tar.gz containing paths
// relative to dir. Only regular files are accepted.
func buildSiteArchive(dir string) (*os.File, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	root := filepath.Clean(dir)
	f, err := os.CreateTemp("", "dockroll-site-*.tar.gz")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%q is not a regular file (symlinks and specials are not supported)", relSlash)
		}
		fi, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		hdr := &tar.Header{
			Name:     relSlash,
			Mode:     0o644,
			Size:     fi.Size(),
			ModTime:  fi.ModTime(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, src)
		closeErr := src.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	closeErr := tw.Close()
	gwErr := gw.Close()
	if walkErr != nil {
		cleanup()
		return nil, walkErr
	}
	if closeErr != nil || gwErr != nil {
		cleanup()
		if closeErr != nil {
			return nil, closeErr
		}
		return nil, gwErr
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, err
	}
	return f, nil
}

func cmdNginxPush(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")
	var checks stringList
	fs.Var(&checks, "check", "URL to GET after reload; expect 2xx (repeatable)")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 2 {
		return fail(stderr, "usage: dockroll nginx push <site> <dir> [--check <url>]...")
	}
	site, dir := pos[0], pos[1]
	archive, err := buildSiteArchive(dir)
	if err != nil {
		return fail(stderr, "pack %s: %v", dir, err)
	}
	defer func() {
		name := archive.Name()
		_ = archive.Close()
		_ = os.Remove(name)
	}()

	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	path := "/internal/sites/" + url.PathEscape(site) + "/push"
	if len(checks) > 0 {
		q := url.Values{}
		for _, c := range checks {
			q.Add("check", c)
		}
		path += "?" + q.Encode()
	}
	status, raw, err := client.doStream(http.MethodPost, path, "application/gzip", archive)
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, raw))
	}
	var res siteResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fail(stderr, "unexpected response: %s", strings.TrimSpace(string(raw)))
	}
	if err := printSiteResult(stdout, &res, *asJSON, raw); err != nil {
		return fail(stderr, "write output: %v", err)
	}
	return 0
}

func cmdNginxRollback(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx rollback", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, "usage: dockroll nginx rollback <site>")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	status, raw, err := client.do(http.MethodPost, "/internal/sites/"+url.PathEscape(pos[0])+"/rollback", nil, "")
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, raw))
	}
	var res siteResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fail(stderr, "unexpected response: %s", strings.TrimSpace(string(raw)))
	}
	if err := printSiteResult(stdout, &res, *asJSON, raw); err != nil {
		return fail(stderr, "write output: %v", err)
	}
	return 0
}

type siteStatus struct {
	Site     string `json:"site"`
	Current  string `json:"current"`
	Previous string `json:"previous"`
	Releases []struct {
		ID         string `json:"id"`
		CreatedAt  string `json:"created_at"`
		ConfHash   string `json:"conf_hash"`
		StaticHash string `json:"static_hash"`
		Current    bool   `json:"current"`
	} `json:"releases"`
}

func cmdNginxStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")

	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "usage: dockroll nginx status [--json]")
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	status, raw, err := client.do(http.MethodGet, "/internal/sites", nil, "")
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, raw))
	}
	if *asJSON {
		if err := printJSON(stdout, raw); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	var body struct {
		Sites []siteStatus `json:"sites"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fail(stderr, "unexpected response: %s", strings.TrimSpace(string(raw)))
	}
	if len(body.Sites) == 0 {
		fmt.Fprintln(stdout, "no sites")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SITE\tCURRENT\tPREVIOUS\tRELEASES\tUPDATED")
	for _, st := range body.Sites {
		updated := ""
		if len(st.Releases) > 0 {
			updated = st.Releases[0].CreatedAt
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", st.Site, dash(st.Current), dash(st.Previous), len(st.Releases), localTime(updated))
	}
	if err := tw.Flush(); err != nil {
		return fail(stderr, "write output: %v", err)
	}
	return 0
}

func cmdNginxSecret(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "put" {
		return fail(stderr, "usage: dockroll nginx secret put <name>   (content is read from stdin)")
	}
	fs := flag.NewFlagSet("dockroll nginx secret put", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, rawURL, host := addCommonFlags(fs)
	pos, help, err := parseFlags(fs, args[1:])
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, "usage: dockroll nginx secret put <name>   (content is read from stdin)")
	}
	name := pos[0]
	segs := strings.Split(name, "/")
	escaped := make([]string, len(segs))
	for i, seg := range segs {
		escaped[i] = url.PathEscape(seg)
	}
	client, err := newAPIClient(*cfgPath, *rawURL, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	status, raw, err := client.doStream(http.MethodPut, "/internal/secrets/"+strings.Join(escaped, "/"), "application/octet-stream", stdin)
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, raw))
	}
	var res struct {
		Name  string `json:"name"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fail(stderr, "unexpected response: %s", strings.TrimSpace(string(raw)))
	}
	fmt.Fprintf(stdout, "secret %s stored (%d bytes); run `dockroll nginx reload` to apply\n", res.Name, res.Bytes)
	return 0
}
