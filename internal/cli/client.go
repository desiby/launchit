package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
)

type clientConfig struct {
	Server  string `json:"server"`
	Token   string `json:"token"`
	Project string `json:"project"`
}

func configPath() string {
	if p := os.Getenv("LAUNCHIT_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "launchit", "config.json")
}

func loadConfig() *clientConfig {
	c := &clientConfig{Project: "default"}
	if b, err := os.ReadFile(configPath()); err == nil {
		json.Unmarshal(b, c)
	}
	if v := os.Getenv("LAUNCHIT_SERVER"); v != "" {
		c.Server = v
	}
	if v := os.Getenv("LAUNCHIT_TOKEN"); v != "" {
		c.Token = v
	}
	if v := os.Getenv("LAUNCHIT_PROJECT"); v != "" {
		c.Project = v
	}
	return c
}

func (c *clientConfig) save() error {
	p := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(p, b, 0o600)
}

// client is a thin REST client.
type client struct {
	cfg *clientConfig
	hc  *http.Client
}

func newClient() *client {
	c := loadConfig()
	if c.Server == "" || c.Token == "" {
		fatal("not logged in: run `launchit login --server URL --token TOKEN` (or `launchit up`)")
	}
	return &client{cfg: c, hc: &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}}
}

func (c *client) req(method, path string, body io.Reader, ctype string) *http.Response {
	req, err := http.NewRequest(method, strings.TrimRight(c.cfg.Server, "/")+path, body)
	if err != nil {
		fatal("%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		fatal("cannot reach %s: %v", c.cfg.Server, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var e struct{ Error string }
		b, _ := io.ReadAll(resp.Body)
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			fatal("%s", e.Error)
		}
		fatal("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return resp
}

func (c *client) do(method, path string, in, out any) {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, _ := json.Marshal(in)
		body, ctype = bytes.NewReader(b), "application/json"
	}
	resp := c.req(method, path, body, ctype)
	defer resp.Body.Close()
	if out != nil && resp.StatusCode != 204 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil && err != io.EOF {
			fatal("decode response: %v", err)
		}
	}
}

func (c *client) projectPath(project string) string {
	if project == "" {
		project = c.cfg.Project
	}
	return "/v1/projects/" + url.PathEscape(project)
}

func table(header string, rows [][]string) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, header)
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	w.Flush()
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func bytesHuman(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func newClientHTTP() *http.Client {
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
