// Package docker is a minimal Docker Engine API client over the local unix
// socket (or tcp://). It covers containers, images, builds, networks,
// volumes, logs, stats and archive (used for volume snapshots).
package docker

import (
	"bufio"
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
	"strings"
	"time"
)

// Client talks to dockerd.
type Client struct {
	hc   *http.Client
	base string
}

// New connects to host, e.g. "unix:///var/run/docker.sock" or
// "tcp://10.0.0.5:2375". Empty means the default unix socket.
func New(host string) (*Client, error) {
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	u, err := url.Parse(host)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{MaxIdleConns: 20, IdleConnTimeout: 60 * time.Second, Proxy: nil}
	base := "http://docker"
	switch u.Scheme {
	case "unix":
		path := u.Path
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	case "tcp", "http":
		base = "http://" + u.Host
	default:
		return nil, fmt.Errorf("docker: unsupported host scheme %q", u.Scheme)
	}
	return &Client{hc: &http.Client{Transport: tr}, base: base}, nil
}

// APIError is an error returned by dockerd.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

// IsNotFound reports whether err is a 404 from dockerd.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body io.Reader, ctype string) (*http.Response, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		var m struct{ Message string }
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return nil, &APIError{Status: resp.StatusCode, Message: m.Message}
	}
	return resp, nil
}

func (c *Client) json(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ctype = bytes.NewReader(b), "application/json"
	}
	resp, err := c.do(ctx, method, path, q, body, ctype)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---- system ---------------------------------------------------------------

type Info struct {
	ID            string
	Name          string
	NCPU          int
	MemTotal      int64
	ServerVersion string
	OSType        string
	Architecture  string
	Containers    int
}

func (c *Client) Ping(ctx context.Context) error {
	return c.json(ctx, "GET", "/_ping", nil, nil, nil)
}

func (c *Client) Info(ctx context.Context) (*Info, error) {
	var i Info
	return &i, c.json(ctx, "GET", "/info", nil, nil, &i)
}

// ---- images ---------------------------------------------------------------

type ImageInfo struct {
	ID     string
	Config struct {
		ExposedPorts map[string]struct{}
		Env          []string
	}
}

func (c *Client) ImageInspect(ctx context.Context, ref string) (*ImageInfo, error) {
	var i ImageInfo
	return &i, c.json(ctx, "GET", "/images/"+ref+"/json", nil, nil, &i)
}

// streamErr reads a JSON-lines progress stream, forwarding "stream" output
// to w and returning the first error message.
func streamErr(r io.Reader, w io.Writer) error {
	dec := json.NewDecoder(r)
	for {
		var m struct {
			Stream, Status, Error string
			Aux                   json.RawMessage
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return errors.New(m.Error)
		}
		if w != nil {
			if m.Stream != "" {
				io.WriteString(w, m.Stream)
			} else if m.Status != "" {
				io.WriteString(w, m.Status+"\n")
			}
		}
	}
}

// ImagePull pulls ref (e.g. "nginx:1.27"). Progress is written to w if non-nil.
func (c *Client) ImagePull(ctx context.Context, ref string, w io.Writer) error {
	name, tag := SplitRef(ref)
	q := url.Values{"fromImage": {name}, "tag": {tag}}
	resp, err := c.do(ctx, "POST", "/images/create", q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return streamErr(resp.Body, w)
}

// EnsureImage pulls ref if it is not present locally.
func (c *Client) EnsureImage(ctx context.Context, ref string, w io.Writer) error {
	if _, err := c.ImageInspect(ctx, ref); err == nil {
		return nil
	}
	return c.ImagePull(ctx, ref, w)
}

// SplitRef splits an image reference into name and tag (default "latest").
func SplitRef(ref string) (string, string) {
	if i := strings.Index(ref, "@"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	slash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > slash {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

// ImageBuild builds a tar build context and tags it. Build output goes to w.
func (c *Client) ImageBuild(ctx context.Context, tarCtx io.Reader, tag, dockerfile string, buildArgs map[string]string, w io.Writer) error {
	q := url.Values{"t": {tag}, "rm": {"1"}, "forcerm": {"1"}}
	if dockerfile != "" {
		q.Set("dockerfile", dockerfile)
	}
	if len(buildArgs) > 0 {
		b, _ := json.Marshal(buildArgs)
		q.Set("buildargs", string(b))
	}
	resp, err := c.do(ctx, "POST", "/build", q, tarCtx, "application/x-tar")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return streamErr(resp.Body, w)
}

// ---- containers -------------------------------------------------------------

type PortBinding struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:"HostPort"`
}

type RestartPolicy struct {
	Name              string `json:"Name"`
	MaximumRetryCount int    `json:"MaximumRetryCount,omitempty"`
}

type Mount struct {
	Type     string `json:"Type"` // "volume" | "bind"
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly,omitempty"`
}

type HostConfig struct {
	PortBindings  map[string][]PortBinding `json:"PortBindings,omitempty"`
	RestartPolicy RestartPolicy            `json:"RestartPolicy"`
	Memory        int64                    `json:"Memory,omitempty"`
	NanoCPUs      int64                    `json:"NanoCpus,omitempty"`
	Mounts        []Mount                  `json:"Mounts,omitempty"`
	NetworkMode   string                   `json:"NetworkMode,omitempty"`
	DNS           []string                 `json:"Dns,omitempty"`
	DNSSearch     []string                 `json:"DnsSearch,omitempty"`
	ExtraHosts    []string                 `json:"ExtraHosts,omitempty"`
	LogConfig     *LogConfig               `json:"LogConfig,omitempty"`
}

type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

type HealthConfig struct {
	Test     []string      `json:"Test,omitempty"`
	Interval time.Duration `json:"Interval,omitempty"`
	Timeout  time.Duration `json:"Timeout,omitempty"`
	Retries  int           `json:"Retries,omitempty"`
}

type EndpointSettings struct {
	Aliases []string `json:"Aliases,omitempty"`
}

type NetworkingConfig struct {
	EndpointsConfig map[string]*EndpointSettings `json:"EndpointsConfig,omitempty"`
}

type ContainerConfig struct {
	Image            string              `json:"Image"`
	Cmd              []string            `json:"Cmd,omitempty"`
	Entrypoint       []string            `json:"Entrypoint,omitempty"`
	Env              []string            `json:"Env,omitempty"`
	Labels           map[string]string   `json:"Labels,omitempty"`
	ExposedPorts     map[string]struct{} `json:"ExposedPorts,omitempty"`
	Hostname         string              `json:"Hostname,omitempty"`
	WorkingDir       string              `json:"WorkingDir,omitempty"`
	Healthcheck      *HealthConfig       `json:"Healthcheck,omitempty"`
	HostConfig       HostConfig          `json:"HostConfig"`
	NetworkingConfig *NetworkingConfig   `json:"NetworkingConfig,omitempty"`
}

// ContainerCreate creates a container and returns its ID.
func (c *Client) ContainerCreate(ctx context.Context, name string, cfg *ContainerConfig) (string, error) {
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	var out struct{ Id string }
	err := c.json(ctx, "POST", "/containers/create", q, cfg, &out)
	return out.Id, err
}

func (c *Client) ContainerStart(ctx context.Context, id string) error {
	err := c.json(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotModified {
		return nil
	}
	return err
}

func (c *Client) ContainerStop(ctx context.Context, id string, timeout time.Duration) error {
	q := url.Values{"t": {fmt.Sprint(int(timeout.Seconds()))}}
	err := c.json(ctx, "POST", "/containers/"+id+"/stop", q, nil, nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotModified {
		return nil
	}
	return err
}

func (c *Client) ContainerRemove(ctx context.Context, id string, force bool) error {
	q := url.Values{"force": {fmt.Sprint(force)}, "v": {"false"}}
	err := c.json(ctx, "DELETE", "/containers/"+id, q, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

type ContainerSummary struct {
	ID      string `json:"Id"`
	Names   []string
	Image   string
	State   string
	Status  string
	Labels  map[string]string
	Created int64
	Ports   []struct {
		IP          string
		PrivatePort int
		PublicPort  int
		Type        string
	}
}

// ContainerList lists containers (including stopped) matching labels.
func (c *Client) ContainerList(ctx context.Context, labels map[string]string) ([]ContainerSummary, error) {
	f := map[string][]string{}
	for k, v := range labels {
		if v == "" {
			f["label"] = append(f["label"], k)
		} else {
			f["label"] = append(f["label"], k+"="+v)
		}
	}
	fb, _ := json.Marshal(f)
	var out []ContainerSummary
	return out, c.json(ctx, "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(fb)}}, nil, &out)
}

type ContainerJSON struct {
	ID    string `json:"Id"`
	Name  string
	State struct {
		Status     string
		Running    bool
		ExitCode   int
		Error      string
		StartedAt  string
		FinishedAt string
		Health     *struct{ Status string }
	}
	RestartCount int
	Config       struct {
		Image  string
		Labels map[string]string
		Env    []string
	}
	NetworkSettings struct {
		Ports    map[string][]PortBinding
		Networks map[string]struct {
			IPAddress string
		}
	}
}

func (c *Client) ContainerInspect(ctx context.Context, id string) (*ContainerJSON, error) {
	var out ContainerJSON
	return &out, c.json(ctx, "GET", "/containers/"+id+"/json", nil, nil, &out)
}

// LogOptions controls ContainerLogs.
type LogOptions struct {
	Tail       string // "all" or a number
	Follow     bool
	Timestamps bool
	Since      int64     // unix seconds
	SinceTime  time.Time // takes precedence over Since; nanosecond precision
}

// ContainerLogs returns a demultiplexed log stream (stdout and stderr
// merged). Close the reader when done.
func (c *Client) ContainerLogs(ctx context.Context, id string, o LogOptions) (io.ReadCloser, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {fmt.Sprint(o.Follow)}, "timestamps": {fmt.Sprint(o.Timestamps)}}
	if o.Tail != "" {
		q.Set("tail", o.Tail)
	}
	if !o.SinceTime.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", o.SinceTime.Unix(), o.SinceTime.Nanosecond()))
	} else if o.Since > 0 {
		q.Set("since", fmt.Sprint(o.Since))
	}
	resp, err := c.do(ctx, "GET", "/containers/"+id+"/logs", q, nil, "")
	if err != nil {
		return nil, err
	}
	if resp.Header.Get("Content-Type") == "application/vnd.docker.raw-stream" {
		return resp.Body, nil // TTY: not multiplexed
	}
	pr, pw := io.Pipe()
	go func() {
		defer resp.Body.Close()
		pw.CloseWithError(demux(resp.Body, pw))
	}()
	return pr, nil
}

func demux(r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		if _, err := io.CopyN(w, br, int64(n)); err != nil {
			return err
		}
	}
}

// Stats is a reduced one-shot stats sample.
type Stats struct {
	CPUPercent float64 `json:"cpu_percent"`
	MemUsage   int64   `json:"mem_usage"`
	MemLimit   int64   `json:"mem_limit"`
	NetRx      int64   `json:"net_rx"`
	NetTx      int64   `json:"net_tx"`
}

func (c *Client) ContainerStats(ctx context.Context, id string) (*Stats, error) {
	var raw struct {
		CPUStats struct {
			CPUUsage struct {
				TotalUsage int64 `json:"total_usage"`
			} `json:"cpu_usage"`
			SystemUsage int64 `json:"system_cpu_usage"`
			OnlineCPUs  int   `json:"online_cpus"`
		} `json:"cpu_stats"`
		PreCPUStats struct {
			CPUUsage struct {
				TotalUsage int64 `json:"total_usage"`
			} `json:"cpu_usage"`
			SystemUsage int64 `json:"system_cpu_usage"`
		} `json:"precpu_stats"`
		MemoryStats struct {
			Usage int64            `json:"usage"`
			Limit int64            `json:"limit"`
			Stats map[string]int64 `json:"stats"`
		} `json:"memory_stats"`
		Networks map[string]struct {
			RxBytes int64 `json:"rx_bytes"`
			TxBytes int64 `json:"tx_bytes"`
		} `json:"networks"`
	}
	if err := c.json(ctx, "GET", "/containers/"+id+"/stats", url.Values{"stream": {"false"}, "one-shot": {"false"}}, nil, &raw); err != nil {
		return nil, err
	}
	s := &Stats{MemLimit: raw.MemoryStats.Limit}
	s.MemUsage = raw.MemoryStats.Usage - raw.MemoryStats.Stats["inactive_file"]
	cpuDelta := float64(raw.CPUStats.CPUUsage.TotalUsage - raw.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(raw.CPUStats.SystemUsage - raw.PreCPUStats.SystemUsage)
	if sysDelta > 0 && cpuDelta > 0 {
		n := raw.CPUStats.OnlineCPUs
		if n == 0 {
			n = 1
		}
		s.CPUPercent = cpuDelta / sysDelta * float64(n) * 100
	}
	for _, n := range raw.Networks {
		s.NetRx += n.RxBytes
		s.NetTx += n.TxBytes
	}
	return s, nil
}

// ArchiveGet returns a tar stream of path inside the container. Works on
// stopped containers, which is how volume snapshots avoid needing a
// running helper.
func (c *Client) ArchiveGet(ctx context.Context, id, path string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, "GET", "/containers/"+id+"/archive", url.Values{"path": {path}}, nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// ArchivePut extracts a tar stream into path inside the container.
func (c *Client) ArchivePut(ctx context.Context, id, path string, tar io.Reader) error {
	resp, err := c.do(ctx, "PUT", "/containers/"+id+"/archive", url.Values{"path": {path}}, tar, "application/x-tar")
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// ---- networks & volumes -------------------------------------------------------

type NetworkInfo struct {
	ID      string `json:"Id"`
	Name    string
	Driver  string
	Options map[string]string
	IPAM    struct {
		Config []struct{ Subnet, Gateway string }
	}
}

func (c *Client) NetworkInspect(ctx context.Context, name string) (*NetworkInfo, error) {
	var n NetworkInfo
	return &n, c.json(ctx, "GET", "/networks/"+name, nil, nil, &n)
}

// NetworkEnsure creates a bridge network if missing.
func (c *Client) NetworkEnsure(ctx context.Context, name string, labels map[string]string) (*NetworkInfo, error) {
	if n, err := c.NetworkInspect(ctx, name); err == nil {
		return n, nil
	}
	body := map[string]any{"Name": name, "Driver": "bridge", "Labels": labels, "CheckDuplicate": true}
	if err := c.json(ctx, "POST", "/networks/create", nil, body, nil); err != nil {
		var ae *APIError
		if !(errors.As(err, &ae) && ae.Status == http.StatusConflict) {
			return nil, err
		}
	}
	return c.NetworkInspect(ctx, name)
}

func (c *Client) NetworkRemove(ctx context.Context, name string) error {
	err := c.json(ctx, "DELETE", "/networks/"+name, nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

type VolumeInfo struct {
	Name       string
	Driver     string
	Mountpoint string
	Labels     map[string]string
}

// VolumeExists reports whether a named volume exists.
func (c *Client) VolumeExists(ctx context.Context, name string) (bool, error) {
	var v VolumeInfo
	err := c.json(ctx, "GET", "/volumes/"+name, nil, nil, &v)
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// VolumeEnsure creates a named volume if missing.
func (c *Client) VolumeEnsure(ctx context.Context, name, driver string, opts, labels map[string]string) (*VolumeInfo, error) {
	var v VolumeInfo
	if err := c.json(ctx, "GET", "/volumes/"+name, nil, nil, &v); err == nil {
		return &v, nil
	}
	if driver == "" {
		driver = "local"
	}
	body := map[string]any{"Name": name, "Driver": driver, "DriverOpts": opts, "Labels": labels}
	return &v, c.json(ctx, "POST", "/volumes/create", nil, body, &v)
}

func (c *Client) VolumeRemove(ctx context.Context, name string) error {
	err := c.json(ctx, "DELETE", "/volumes/"+name, nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) VolumeList(ctx context.Context, label string) ([]VolumeInfo, error) {
	var out struct{ Volumes []VolumeInfo }
	q := url.Values{}
	if label != "" {
		fb, _ := json.Marshal(map[string][]string{"label": {label}})
		q.Set("filters", string(fb))
	}
	return out.Volumes, c.json(ctx, "GET", "/volumes", q, nil, &out)
}

// ImagePush pushes ref to its registry. Registry credentials, if needed,
// come from REGISTRY_AUTH (base64 JSON per the Engine API); empty works for
// unauthenticated private registries.
func (c *Client) ImagePush(ctx context.Context, ref string, w io.Writer) error {
	name, tag := SplitRef(ref)
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+"/images/"+name+"/push?tag="+url.QueryEscape(tag), nil)
	if err != nil {
		return err
	}
	auth := os.Getenv("REGISTRY_AUTH")
	if auth == "" {
		auth = "e30=" // base64("{}")
	}
	req.Header.Set("X-Registry-Auth", auth)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return &APIError{Status: resp.StatusCode, Message: string(b)}
	}
	return streamErr(resp.Body, w)
}

// ImageSave exports an image as a tar stream (docker save).
func (c *Client) ImageSave(ctx context.Context, ref string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, "GET", "/images/"+ref+"/get", nil, nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// ImageLoad imports a tar stream produced by ImageSave (docker load).
func (c *Client) ImageLoad(ctx context.Context, tar io.Reader) error {
	resp, err := c.do(ctx, "POST", "/images/load", url.Values{"quiet": {"1"}}, tar, "application/x-tar")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return streamErr(resp.Body, nil)
}

// NetworkEnsureSubnet creates a bridge network with a fixed subnet if it is
// missing. An existing network is returned unchanged.
func (c *Client) NetworkEnsureSubnet(ctx context.Context, name, subnet, gateway string, labels, opts map[string]string) (*NetworkInfo, error) {
	if n, err := c.NetworkInspect(ctx, name); err == nil {
		return n, nil
	}
	o := map[string]string{"com.docker.network.bridge.name": bridgeName(name)}
	for k, v := range opts {
		o[k] = v
	}
	body := map[string]any{
		"Name": name, "Driver": "bridge", "Labels": labels, "CheckDuplicate": true,
		"IPAM":    map[string]any{"Driver": "default", "Config": []map[string]string{{"Subnet": subnet, "Gateway": gateway}}},
		"Options": o,
	}
	if err := c.json(ctx, "POST", "/networks/create", nil, body, nil); err != nil {
		var ae *APIError
		if !(errors.As(err, &ae) && ae.Status == http.StatusConflict) {
			return nil, err
		}
	}
	return c.NetworkInspect(ctx, name)
}

// bridgeName derives a stable Linux interface name (max 15 chars).
func bridgeName(network string) string {
	n := "br-" + strings.TrimPrefix(network, "lit-")
	if len(n) > 15 {
		n = n[:15]
	}
	return n
}
