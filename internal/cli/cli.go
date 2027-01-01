// Package cli implements the dockroll management subcommands. They talk to the
// local daemon over the control socket, or to a remote daemon over SSH with
// --host.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/upgrader"
)

const usageText = `dockroll - zero-downtime deployment daemon for single-host Docker

Usage:
  dockroll deploy add <path>...        stage compose + extra files into the local upload bundle
  dockroll deploy push [flags]         upload the bundle and verify it (deployment runs asynchronously)
  dockroll services [flags]           list services
  dockroll status <name> [flags]      show one service
  dockroll job <job-id> [flags]       show deployment progress
  dockroll logs <name> [flags]        show logs of the current slot
  dockroll nginx add <path>...        stage files (by basename) into the local upload bundle
  dockroll nginx push [flags]         upload the bundle and verify integrity (apply runs asynchronously)
  dockroll nginx reload [flags]       validate and reload nginx (shared lock with deploys)
  dockroll nginx status               show active config id and recent tasks
  dockroll upgrade [flags]            replace the binaries with the latest release, then offer to restart
  dockroll serve [flags]              start the daemon (dispatches to dockroll-agent serve)
  dockroll agent [args]               run dockroll-agent directly (plugin dispatch)
  dockroll version                    print the version
  dockroll help                       show this help

Common flags (deploy push / nginx push|status|reload / services / status / job / logs):
  --config <path>   config file (default /etc/dockroll/config.yaml); resolves the control socket
  --host <target>   remote daemon over SSH (user@host); the remote dockroll-agent relay
                    pipes HTTP to the control socket (default: $DOCKROLL_SSH_HOST)
  --json            print raw JSON instead of a table (deploy push / nginx push / services / status / job)

Deploy push flags:
  (the image comes from the primary service's image: in the compose file; there is no image flag)

Logs flags:
  --full             show the full operation log (dockroll.log) instead of deploy.log
  -n <lines>         print the last N lines (default 50, 0 for everything)
  -f                 follow the log as it grows

Upgrade flags:
  --config <path>    config file used to locate the daemon for the post-restart health check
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
		return cmdDeploy(args[1:], stdout, stderr)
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

// apiClientFactory is overridable in tests so they can point the CLI at a
// local test server.
var apiClientFactory = newAPIClient

func newAPIClient(cfgPath, host string) (*apiClient, error) {
	cfg, err := config.Load(cfgPath, config.Overrides{})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		host = strings.TrimSpace(os.Getenv("DOCKROLL_SSH_HOST"))
	}
	if h := strings.TrimSpace(host); h != "" {
		// SSH is the transport and the authentication; the dummy base is only
		// used to build request URLs, the dialer ignores it.
		return &apiClient{base: "http://dockroll.internal", hc: newSSHHTTPClient(h, os.Stderr)}, nil
	}
	// Local: the CLI talks to the daemon over the control socket. The socket is
	// gated by its file permissions (0660 root:dockroll).
	if sp := strings.TrimSpace(cfg.ControlSocket); sp != "" &&
		!strings.EqualFold(sp, "off") && !strings.EqualFold(sp, "none") {
		if fi, serr := os.Stat(sp); serr == nil && fi.Mode()&os.ModeSocket != 0 {
			return &apiClient{base: "http://dockroll.internal", hc: newUnixHTTPClient(sp)}, nil
		}
	}
	return nil, fmt.Errorf("control socket %s not found; start dockroll on this host or set --host user@host / DOCKROLL_SSH_HOST to reach a remote daemon",
		strings.TrimSpace(cfg.ControlSocket))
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

func addCommonFlags(fs *flag.FlagSet) (cfgPath, host *string) {
	cfgPath = fs.String("config", config.DefaultConfigPath, "config file path")
	host = fs.String("host", "", "remote daemon over SSH (user@host; default $DOCKROLL_SSH_HOST)")
	return cfgPath, host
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

// active returns deployments that are queued or running, plus queued/running
// background tasks (a queued deploy task has no deployment job yet).
func (c *apiClient) active() ([]jobInfo, []taskInfo, error) {
	status, body, err := c.do(http.MethodGet, "/internal/active", nil, "")
	if err != nil {
		return nil, nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil, errEndpointUnsupported
	}
	if status != http.StatusOK {
		return nil, nil, apiError(status, body)
	}
	var list struct {
		Active []jobInfo  `json:"active"`
		Tasks  []taskInfo `json:"tasks"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, nil, fmt.Errorf("decode active deployments: %w", err)
	}
	return list.Active, list.Tasks, nil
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

func cmdDeploy(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fail(stderr, "usage: dockroll deploy <add <file-or-dir>... | push [flags]>")
	}
	switch args[0] {
	case "add":
		return cmdDeployAdd(args[1:], stdout, stderr)
	case "push":
		return cmdDeployPush(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "usage: dockroll deploy add <file-or-dir>... | deploy push [flags]")
		return 0
	default:
		return fail(stderr, "unknown deploy subcommand %q (use deploy add / deploy push)", args[0])
	}
}

func cmdServices(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll services", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, host := addCommonFlags(fs)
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
	client, err := apiClientFactory(*cfgPath, *host)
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			s.Name,
			dash(s.Strategy),
			dash(s.CurrentImage),
			dash(s.Endpoint),
			yesNo(s.Running),
			portOrDash(s.CurrentPort),
			canaryText(s.Strategy, s.CanarySeconds),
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

// canaryText shows the canary window only for bluegreen services; singleton
// ignores canary_seconds even though the field carries the effective default.
func canaryText(strategy string, seconds int) string {
	if strategy != "bluegreen" {
		return "-"
	}
	return fmt.Sprintf("%ds", seconds)
}

// --- status ------------------------------------------------------------------

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, host := addCommonFlags(fs)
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
	client, err := apiClientFactory(*cfgPath, *host)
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
		{"canary_seconds", canaryText(found.Strategy, found.CanarySeconds)},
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
	cfgPath, host := addCommonFlags(fs)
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
	client, err := apiClientFactory(*cfgPath, *host)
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
	cfgPath, host := addCommonFlags(fs)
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
	if strings.TrimSpace(*host) != "" || strings.TrimSpace(os.Getenv("DOCKROLL_SSH_HOST")) != "" {
		return fail(stderr, "logs reads slot files on the daemon host; run it there without --host/DOCKROLL_SSH_HOST")
	}
	client, err := apiClientFactory(*cfgPath, *host)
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
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, []taskInfo, error) { return c.active() }
	upgradePrompt     = promptTTY
	upgradeRestart    = restartSystemdService
	upgradeWait       = waitServiceVersion
)

const serviceUnit = "dockroll"

func cmdUpgrade(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultConfigPath, "config file path")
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
	client, err := apiClientFactory(*cfgPath, "")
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
	jobs, tasks, aerr := upgradeActiveJobs(client)
	if aerr != nil && !errors.Is(aerr, errEndpointUnsupported) {
		return fail(stderr, "cannot query active deployments: %v (not restarting automatically; run: systemctl restart dockroll)", aerr)
	}
	if len(jobs) > 0 || len(tasks) > 0 {
		if err := upgrader.MarkRestartPending(binPath); err != nil {
			return fail(stderr, "binary upgraded to %s, but writing the restart marker failed: %v (run: systemctl restart dockroll)", res.NewVersion, err)
		}
		fmt.Fprintln(stdout, "work is still in progress; the upgrade will be applied automatically:")
		for _, j := range jobs {
			fmt.Fprintf(stdout, "  job %s service=%s step=%s\n", dash(j.ID), dash(j.Service), dash(j.Step))
		}
		for _, t := range tasks {
			fmt.Fprintf(stdout, "  task %s kind=%s status=%s step=%s\n", dash(t.ID), dash(t.Kind), t.Status, dash(t.Step))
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

// --- upload bundles ----------------------------------------------------------

type taskAccept struct {
	ID            string `json:"id"`
	TaskID        string `json:"task_id"`
	Kind          string `json:"kind"`
	Status        string `json:"status"`
	ReleaseID     string `json:"release_id"`
	ReleaseStatus string `json:"release_status"`
	Service       string `json:"service"`
	Image         string `json:"image"`
}

type taskInfo struct {
	ID      string `json:"task_id"`
	Kind    string `json:"kind"`
	Status  string `json:"status"`
	Step    string `json:"step"`
	Error   string `json:"error"`
	Payload string `json:"payload"`
	Result  string `json:"result"`
}

func postMeta(client *apiClient, meta bundle.Meta) (int, []byte, error) {
	data, err := json.Marshal(meta)
	if err != nil {
		return 0, nil, err
	}
	var status int
	var body []byte
	var lerr error
	for attempt := 0; attempt < 3; attempt++ {
		status, body, lerr = client.do(http.MethodPost, "/internal/uploads", data, "application/json")
		if lerr == nil && status < 500 {
			return status, body, nil
		}
		time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
	}
	if lerr == nil {
		lerr = apiError(status, body)
	}
	return status, body, lerr
}

// uploadStagedArchive streams the archive staged by `add` unchanged (it is
// deterministic, so its bytes match the content id computed at add time).
func uploadStagedArchive(client *apiClient, meta bundle.Meta) ([]byte, error) {
	archive := bundle.ArchivePath(bundle.Dir())
	path := "/internal/uploads/" + url.PathEscape(meta.ID)
	if meta.Kind == "deploy" && meta.SubmissionID != "" {
		path += "?submission_id=" + url.QueryEscape(meta.SubmissionID)
	}
	var status int
	var body []byte
	var lerr error
	for attempt := 0; attempt < 3; attempt++ {
		f, oerr := os.Open(archive)
		if oerr != nil {
			return nil, fmt.Errorf("open staged archive: %w", oerr)
		}
		status, body, lerr = client.doStream(http.MethodPut, path, "application/gzip", f)
		_ = f.Close()
		if lerr == nil && status < 500 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
	}
	if lerr != nil {
		return nil, lerr
	}
	if status != http.StatusAccepted && status != http.StatusOK {
		return nil, apiError(status, body)
	}
	return body, nil
}

// pushDeployBundle uploads a deploy bundle and verifies it. The image comes
// from the compose file; the push ends once the daemon records the service
// release and queues its deployment.
func pushDeployBundle(client *apiClient, meta bundle.Meta, stdout, stderr io.Writer, asJSON bool) int {
	dir := bundle.Dir()
	if _, serr := os.Stat(filepath.Join(dir, filepath.FromSlash(meta.Files[0].Path))); serr != nil {
		return fail(stderr, "bundle %s is missing staged files: %v (run add again)", meta.ID, serr)
	}
	if meta.SubmissionID == "" {
		meta.SubmissionID = bundle.NewSubmissionID()
		if meta.SubmissionID == "" {
			return fail(stderr, "generate submission id: secure random source unavailable")
		}
	}
	if err := bundle.SaveMeta(bundle.MetaFile(), meta); err != nil {
		return fail(stderr, "save bundle metadata: %v", err)
	}
	status, body, err := postMeta(client, meta)
	if err != nil {
		return fail(stderr, "send bundle-meta: %v", err)
	}
	if status != http.StatusCreated && status != http.StatusAccepted && status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, body))
	}
	var init struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &init)
	if init.Status == "already-present" {
		// The daemon already holds this content id: upload is skipped, the
		// bundle state was reset for re-processing (nginx re-apply / deploy).
		var acc taskAccept
		_ = json.Unmarshal(body, &acc)
		_ = bundle.Clear(bundle.Dir(), bundle.MetaFile())
		if asJSON {
			if err := printJSON(stdout, body); err != nil {
				return fail(stderr, "write output: %v", err)
			}
			return 0
		}
		printDeployAccepted(stdout, acc)
		return 0
	}
	raw, err := uploadStagedArchive(client, meta)
	if err != nil {
		return fail(stderr, "upload bundle: %v", err)
	}
	var acc taskAccept
	if err := json.Unmarshal(raw, &acc); err != nil || acc.TaskID == "" {
		return fail(stderr, "unexpected response from daemon: %s", strings.TrimSpace(string(raw)))
	}
	_ = bundle.Clear(bundle.Dir(), bundle.MetaFile())
	if asJSON {
		if err := printJSON(stdout, raw); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	printDeployAccepted(stdout, acc)
	return 0
}

func printDeployAccepted(stdout io.Writer, accepted taskAccept) {
	if accepted.ReleaseID == "" {
		fmt.Fprintf(stdout, "%s\n", accepted.ID)
		return
	}
	status := accepted.ReleaseStatus
	if status == "" {
		status = accepted.Status
	}
	fmt.Fprintf(stdout, "service %s release %s image %s (%s)\n",
		accepted.Service, accepted.ReleaseID, accepted.Image, status)
}

// pushNginxBundle uploads the staged nginx bundle. The push flow ends once the
// daemon confirms integrity of the uploaded files; applying the config is an
// independent asynchronous task (observed via `nginx status`).
func pushNginxBundle(client *apiClient, meta bundle.Meta, stdout, stderr io.Writer, asJSON bool) int {
	dir := bundle.Dir()
	if _, serr := os.Stat(filepath.Join(dir, filepath.FromSlash(meta.Files[0].Path))); serr != nil {
		return fail(stderr, "bundle %s is missing staged files: %v (run add again)", meta.ID, serr)
	}
	status, body, err := postMeta(client, meta)
	if err != nil {
		return fail(stderr, "send bundle-meta: %v", err)
	}
	if status != http.StatusCreated && status != http.StatusAccepted && status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, body))
	}
	var init struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &init)
	if init.Status == "already-present" {
		_ = bundle.Clear(bundle.Dir(), bundle.MetaFile())
		if asJSON {
			if err := printJSON(stdout, body); err != nil {
				return fail(stderr, "write output: %v", err)
			}
			return 0
		}
		fmt.Fprintf(stdout, "%s\n", init.ID)
		return 0
	}
	raw, err := uploadStagedArchive(client, meta)
	if err != nil {
		return fail(stderr, "upload bundle: %v", err)
	}
	var res struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.ID == "" || res.Status != "verified" {
		return fail(stderr, "unexpected response from daemon: %s", strings.TrimSpace(string(raw)))
	}
	_ = bundle.Clear(bundle.Dir(), bundle.MetaFile())
	if asJSON {
		if err := printJSON(stdout, raw); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	fmt.Fprintf(stdout, "%s\n", res.ID)
	return 0
}

// finalizeBundle stages the deterministic archive for a freshly added bundle,
// derives its content id (sha1:<hex of the archive>) and persists the meta.
func finalizeBundle(meta bundle.Meta) (bundle.Meta, error) {
	dir := bundle.Dir()
	_, id, err := bundle.WriteArchiveToFile(dir, meta, bundle.ArchivePath(dir))
	if err != nil {
		return meta, err
	}
	meta.ID = id
	if err := bundle.SaveMeta(bundle.MetaFile(), meta); err != nil {
		return meta, err
	}
	return meta, nil
}

// --- deploy add / push -------------------------------------------------------

func cmdDeployAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll deploy add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	_, _ = addCommonFlags(fs)
	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) == 0 {
		return fail(stderr, "usage: dockroll deploy add <file-or-dir>...")
	}
	meta, err := bundle.Add("deploy", pos)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	meta, err = finalizeBundle(meta)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	fmt.Fprintf(stdout, "bundle %s staged (%d files); run `dockroll deploy push`\n", meta.ID, len(meta.Files))
	return 0
}

// validateDeployBundle is the basic client-side check before a deploy push:
// the bundle has to carry docker-compose.yml (or compose.yml). Mirrors the
// server-side rule so a bad bundle fails locally instead of after upload.
func validateDeployBundle(meta bundle.Meta) error {
	for _, f := range meta.Files {
		if f.Path == "docker-compose.yml" || f.Path == "compose.yml" {
			return nil
		}
	}
	return fmt.Errorf("deploy bundle must contain docker-compose.yml: run `dockroll deploy add ./docker-compose.yml` first")
}

func cmdDeployPush(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll deploy push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")
	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "deploy push takes no positional arguments (got %q); usage: dockroll deploy push [flags]", strings.Join(pos, " "))
	}
	meta, err := bundle.LoadMeta(bundle.MetaFile())
	if err != nil {
		return fail(stderr, "load bundle: %v (run `dockroll deploy add` first)", err)
	}
	if meta.Kind != "deploy" {
		return fail(stderr, "bundle %s is for %s, not deploy", meta.ID, meta.Kind)
	}
	// The primary service name and image come from the compose file; the
	// request carries no overrides.
	if err := meta.Validate(); err != nil {
		return fail(stderr, "%v", err)
	}
	// Basic pre-push check: a deploy bundle must contain a compose file.
	if err := validateDeployBundle(meta); err != nil {
		return fail(stderr, "%v", err)
	}
	if meta.SubmissionID == "" {
		meta.SubmissionID = bundle.NewSubmissionID()
		if meta.SubmissionID == "" {
			return fail(stderr, "generate submission id: secure random source unavailable")
		}
	}
	if err := bundle.SaveMeta(bundle.MetaFile(), meta); err != nil {
		return fail(stderr, "%v", err)
	}
	client, err := apiClientFactory(*cfgPath, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	return pushDeployBundle(client, meta, stdout, stderr, *asJSON)
}

// --- nginx -------------------------------------------------------------------

func cmdNginx(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return fail(stderr, "usage: dockroll nginx <add|push|status|reload> [flags]")
	}
	switch args[0] {
	case "add":
		return cmdNginxAdd(args[1:], stdout, stderr)
	case "push":
		return cmdNginxPush(args[1:], stdout, stderr)
	case "reload":
		return cmdNginxReload(args[1:], stdout, stderr)
	case "status":
		return cmdNginxStatus(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "usage: dockroll nginx <add <file-or-dir>...|push|reload|status> [flags]")
		return 0
	default:
		return fail(stderr, "unknown nginx subcommand %q", args[0])
	}
}

func cmdNginxAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	_, _ = addCommonFlags(fs)
	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) == 0 {
		return fail(stderr, "usage: dockroll nginx add <file-or-dir>...")
	}
	meta, err := bundle.Add("nginx", pos)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	meta, err = finalizeBundle(meta)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	fmt.Fprintf(stdout, "bundle %s staged (%d files); run `dockroll nginx push`\n", meta.ID, len(meta.Files))
	return 0
}

func cmdNginxPush(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")
	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "usage: dockroll nginx push")
	}
	meta, err := bundle.LoadMeta(bundle.MetaFile())
	if err != nil {
		return fail(stderr, "load bundle: %v (run `dockroll nginx add` first)", err)
	}
	if meta.Kind != "nginx" {
		return fail(stderr, "bundle %s is for %s, not nginx", meta.ID, meta.Kind)
	}
	client, err := apiClientFactory(*cfgPath, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	return pushNginxBundle(client, meta, stdout, stderr, *asJSON)
}

func cmdNginxReload(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx reload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, host := addCommonFlags(fs)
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
	client, err := apiClientFactory(*cfgPath, *host)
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

func cmdNginxStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("dockroll nginx status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath, host := addCommonFlags(fs)
	asJSON := fs.Bool("json", false, "print raw JSON")
	pos, help, err := parseFlags(fs, args)
	if help {
		return 0
	}
	if err != nil {
		return fail(stderr, "%v", err)
	}
	if len(pos) != 0 {
		return fail(stderr, "usage: dockroll nginx status")
	}
	client, err := apiClientFactory(*cfgPath, *host)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	status, body, err := client.do(http.MethodGet, "/internal/nginx/status", nil, "")
	if err != nil {
		return fail(stderr, "request failed: %v", err)
	}
	if status != http.StatusOK {
		return fail(stderr, "%v", apiError(status, body))
	}
	if *asJSON {
		if err := printJSON(stdout, body); err != nil {
			return fail(stderr, "write output: %v", err)
		}
		return 0
	}
	var st struct {
		ActiveID  string     `json:"active_id"`
		ActiveDir string     `json:"active_dir"`
		Tasks     []taskInfo `json:"tasks"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return fail(stderr, "unexpected response: %s", strings.TrimSpace(string(body)))
	}
	fmt.Fprintf(stdout, "active: %s (%s)\n", dash(st.ActiveID), dash(st.ActiveDir))
	if len(st.Tasks) > 0 {
		fmt.Fprintln(stdout, "recent tasks:")
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TASK\tKIND\tSTATUS\tSTEP\tRESULT\tERROR")
		for _, t := range st.Tasks {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Kind, t.Status, dash(t.Step), dash(t.Result), dash(t.Error))
		}
		_ = tw.Flush()
	}
	return 0
}
