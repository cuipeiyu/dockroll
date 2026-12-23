// Package docker is a minimal Docker Engine API client speaking HTTP over the
// unix socket (or tcp). It only implements what dockworker needs.
package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

type Client struct {
	hc      *http.Client
	baseURL string
	host    string
}

func New(host string) (*Client, error) {
	if host == "" {
		host = os.Getenv("DOCKER_HOST")
	}
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	c := &Client{host: host}
	tr := &http.Transport{}
	switch {
	case strings.HasPrefix(host, "unix://"):
		sock := strings.TrimPrefix(host, "unix://")
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
		c.baseURL = "http://docker"
	case strings.HasPrefix(host, "tcp://"):
		c.baseURL = "http://" + strings.TrimPrefix(host, "tcp://")
	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
		c.baseURL = strings.TrimRight(host, "/")
	default:
		return nil, fmt.Errorf("unsupported docker host %q", host)
	}
	c.hc = &http.Client{Transport: tr}
	return c, nil
}

func (c *Client) Host() string { return c.host }

func apiError(method, path string, code int, body []byte) error {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return fmt.Errorf("docker %s %s: %d %s", method, path, code, msg)
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return apiError(method, path, resp.StatusCode, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("docker %s %s: decode response: %w", method, path, err)
		}
	}
	return nil
}

func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/_ping", nil, nil)
}

// escRef escapes an image reference path segment-wise, keeping slashes.
func escRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// splitRef splits "repo:tag" into ("repo", "tag") for the pull API.
// References containing a digest are passed through as fromImage.
func splitRef(ref string) (fromImage, tag string) {
	if strings.Contains(ref, "@") {
		return ref, ""
	}
	lastColon := strings.LastIndex(ref, ":")
	lastSlash := strings.LastIndex(ref, "/")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, "latest"
}

func (c *Client) ImagePull(ctx context.Context, ref string) error {
	from, tag := splitRef(ref)
	q := url.Values{}
	q.Set("fromImage", from)
	if tag != "" {
		q.Set("tag", tag)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/images/create?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return apiError(http.MethodPost, "/images/create", resp.StatusCode, data)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("pull %s: read stream: %w", ref, err)
		}
		if m.ErrorDetail.Message != "" {
			return fmt.Errorf("pull %s: %s", ref, m.ErrorDetail.Message)
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, m.Error)
		}
	}
}

type ImageInfo struct {
	ID       string   `json:"Id"`
	RepoTags []string `json:"RepoTags"`
	Config   struct {
		ExposedPorts map[string]json.RawMessage `json:"ExposedPorts"`
	} `json:"Config"`
}

func (c *Client) ImageInspect(ctx context.Context, ref string) (*ImageInfo, error) {
	var info ImageInfo
	if err := c.do(ctx, http.MethodGet, "/images/"+escRef(ref)+"/json", nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (c *Client) ImageRemove(ctx context.Context, idOrRef string) error {
	return c.do(ctx, http.MethodDelete, "/images/"+escRef(idOrRef), nil, nil)
}

type PortBinding struct {
	IP          string `json:"IP"`
	PrivatePort int    `json:"PrivatePort"`
	PublicPort  int    `json:"PublicPort"`
	Type        string `json:"Type"`
}

type ContainerSummary struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	ImageID string            `json:"ImageID"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Labels  map[string]string `json:"Labels"`
	Ports   []PortBinding     `json:"Ports"`
	Created int64             `json:"Created"`
}

// ContainerList lists containers; labels are "key=value" filters (ANDed).
func (c *Client) ContainerList(ctx context.Context, all bool, labels []string) ([]ContainerSummary, error) {
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	if len(labels) > 0 {
		f := map[string][]string{"label": labels}
		b, _ := json.Marshal(f)
		q.Set("filters", string(b))
	}
	var out []ContainerSummary
	if err := c.do(ctx, http.MethodGet, "/containers/json?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type RunSpec struct {
	Name          string
	Image         string
	Env           []string
	Labels        map[string]string
	ContainerPort int
	HostPort      int // 0: do not publish (container network plan)
	Network       string
	Binds         []string
	RestartPolicy string
}

func (c *Client) ContainerCreate(ctx context.Context, spec RunSpec) (string, error) {
	portKey := fmt.Sprintf("%d/tcp", spec.ContainerPort)
	env := spec.Env
	if env == nil {
		env = []string{}
	}
	binds := spec.Binds
	if binds == nil {
		binds = []string{}
	}
	hostCfg := map[string]any{"Binds": binds}
	if spec.RestartPolicy != "" {
		hostCfg["RestartPolicy"] = map[string]any{"Name": spec.RestartPolicy}
	}
	if spec.HostPort > 0 {
		hostCfg["PortBindings"] = map[string]any{
			portKey: []map[string]string{{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(spec.HostPort)}},
		}
	}
	if spec.Network != "" {
		hostCfg["NetworkMode"] = spec.Network
	}
	body := map[string]any{
		"Image":        spec.Image,
		"Env":          env,
		"Labels":       spec.Labels,
		"ExposedPorts": map[string]struct{}{portKey: {}},
		"HostConfig":   hostCfg,
	}
	if spec.Network != "" {
		body["NetworkingConfig"] = map[string]any{
			"EndpointsConfig": map[string]any{spec.Network: map[string]any{}},
		}
	}
	q := url.Values{}
	if spec.Name != "" {
		q.Set("name", spec.Name)
	}
	var resp struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, http.MethodPost, "/containers/create?"+q.Encode(), body, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

type ContainerInspect struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"`
	State struct {
		Running bool   `json:"Running"`
		Status  string `json:"Status"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
		Ports map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"Ports"`
	} `json:"NetworkSettings"`
}

func (c *Client) ContainerInspect(ctx context.Context, id string) (*ContainerInspect, error) {
	var ins ContainerInspect
	if err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &ins); err != nil {
		return nil, err
	}
	return &ins, nil
}

func (c *Client) ContainerStart(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil)
}

func (c *Client) ContainerStop(ctx context.Context, id string, timeout int) error {
	path := "/containers/" + url.PathEscape(id) + "/stop"
	if timeout > 0 {
		path += "?t=" + strconv.Itoa(timeout)
	}
	return c.do(ctx, http.MethodPost, path, nil, nil)
}

func (c *Client) ContainerRemove(ctx context.Context, id string, force bool) error {
	path := "/containers/" + url.PathEscape(id)
	if force {
		path += "?force=1"
	}
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

func (c *Client) ContainerKill(ctx context.Context, id, signal string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill?signal="+url.QueryEscape(signal), nil, nil)
}

// Exec runs cmd inside a running container and returns exit code and combined output.
func (c *Client) Exec(ctx context.Context, containerID string, cmd []string) (int, string, error) {
	var created struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec",
		map[string]any{"Cmd": cmd, "AttachStdout": true, "AttachStderr": true}, &created); err != nil {
		return -1, "", err
	}
	startBody, _ := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/exec/"+url.PathEscape(created.ID)+"/start", bytes.NewReader(startBody))
	if err != nil {
		return -1, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return -1, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return -1, "", apiError(http.MethodPost, "/exec/start", resp.StatusCode, data)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	output := demux(raw)
	var insp struct {
		ExitCode int `json:"ExitCode"`
	}
	if err := c.do(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, &insp); err != nil {
		return -1, output, err
	}
	return insp.ExitCode, output, nil
}

// demux strips Docker's stream multiplexing headers (8 bytes per frame).
func demux(b []byte) string {
	var out bytes.Buffer
	for len(b) >= 8 {
		size := int(binary.BigEndian.Uint32(b[4:8]))
		if size < 0 || len(b) < 8+size {
			break
		}
		out.Write(b[8 : 8+size])
		b = b[8+size:]
	}
	if out.Len() == 0 && len(b) > 0 {
		return string(b)
	}
	return out.String()
}
