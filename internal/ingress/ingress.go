// Package ingress is launchit's built-in HTTP router. It routes requests by
// Host header to ready containers anywhere in the cluster, round-robin,
// with passive failure detection. It needs no extra software, which keeps
// the "cloud in 15 minutes" path short; production clusters that want ACME
// certificates can run Traefik against the control plane's /v1/traefik
// provider instead (or as well).
package ingress

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

type endpoint struct {
	App      string   `json:"app"`
	Project  string   `json:"project"`
	Domains  []string `json:"domains"`
	NodeAddr string   `json:"node_addr"`
	HostPort int      `json:"host_port"`
}

type route struct {
	app      string
	backends []*url.URL
	next     atomic.Uint64
}

// Router is an http.Handler.
type Router struct {
	ServerURL string
	Token     string
	Log       *slog.Logger

	// Redirect sends HTTP to HTTPS for hosts that have a certificate;
	// HTTPSPort is the public HTTPS port used in redirects.
	Redirect  bool
	HTTPSPort string

	mu       sync.RWMutex
	routes   map[string]*route
	failed   sync.Map // backend URL -> time.Time
	proxy    *httputil.ReverseProxy
	hc       *http.Client
	acme     *autocert.Manager
	tlsReady sync.Map // host -> true once a certificate is available
}

func New(serverURL, token string, log *slog.Logger) *Router {
	r := &Router{ServerURL: strings.TrimRight(serverURL, "/"), Token: token, Log: log, routes: map[string]*route{},
		hc: &http.Client{Timeout: 10 * time.Second}}
	r.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			target := pr.In.Context().Value(targetKey{}).(*url.URL)
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		},
		Transport: &retryTransport{r: r, base: &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		}},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			target := req.Context().Value(targetKey{}).(*url.URL)
			r.failed.Store(target.String(), time.Now())
			r.Log.Warn("ingress backend error", "host", req.Host, "backend", target, "err", err)
			http.Error(w, "502 bad gateway: upstream unavailable", http.StatusBadGateway)
		},
		FlushInterval: -1, // stream (SSE, chunked) responses immediately
	}
	return r
}

type targetKey struct{}

// Refresh loads endpoints from the control plane.
func (r *Router) Refresh(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", r.ServerURL+"/v1/agent/endpoints", nil)
	req.Header.Set("Authorization", "Bearer "+r.Token)
	resp, err := r.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("endpoints: %s", resp.Status)
	}
	var eps []endpoint
	if err := json.NewDecoder(resp.Body).Decode(&eps); err != nil {
		return err
	}
	r.SetEndpoints(eps)
	return nil
}

// SetEndpoints rebuilds the routing table.
func (r *Router) SetEndpoints(eps []endpoint) {
	next := map[string]*route{}
	for _, e := range eps {
		if e.HostPort == 0 || e.NodeAddr == "" {
			continue
		}
		u := &url.URL{Scheme: "http", Host: net.JoinHostPort(e.NodeAddr, fmt.Sprint(e.HostPort))}
		for _, d := range e.Domains {
			rt := next[d]
			if rt == nil {
				rt = &route{app: e.Project + "/" + e.App}
				next[d] = rt
			}
			rt.backends = append(rt.backends, u)
		}
	}
	r.mu.Lock()
	for d, rt := range next {
		if old := r.routes[d]; old != nil {
			rt.next.Store(old.next.Load())
		}
	}
	r.routes = next
	r.mu.Unlock()
}

// Run refreshes every interval until ctx ends.
func (r *Router) Run(ctx context.Context, every time.Duration) {
	for {
		if err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
			r.Log.Warn("ingress refresh failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// retryTransport retries bodiless requests on another backend when the
// chosen one refuses the connection (e.g. a container that just stopped).
type retryTransport struct {
	r    *Router
	base http.RoundTripper
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	retryable := req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0
	for attempt := 0; err != nil && retryable && attempt < 2 && req.Context().Err() == nil; attempt++ {
		t.r.failed.Store((&url.URL{Scheme: "http", Host: req.URL.Host}).String(), time.Now())
		host := strings.ToLower(req.Host)
		if h, _, e := net.SplitHostPort(host); e == nil {
			host = h
		}
		next, _ := t.r.pick(host)
		if next == nil || next.Host == req.URL.Host {
			break
		}
		r2 := req.Clone(req.Context())
		r2.URL.Host = next.Host
		resp, err = t.base.RoundTrip(r2)
	}
	return resp, err
}

func (r *Router) pick(host string) (*url.URL, string) {
	r.mu.RLock()
	rt := r.routes[host]
	r.mu.RUnlock()
	if rt == nil || len(rt.backends) == 0 {
		return nil, ""
	}
	n := len(rt.backends)
	start := rt.next.Add(1)
	for i := 0; i < n; i++ {
		b := rt.backends[(int(start)+i)%n]
		if t, ok := r.failed.Load(b.String()); ok && time.Since(t.(time.Time)) < 10*time.Second {
			continue
		}
		return b, rt.app
	}
	return rt.backends[int(start)%n], rt.app // all marked failed: try anyway
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	host := strings.ToLower(req.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	target, app := r.pick(host)
	if target == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, "<h1>404 — no app is serving %s</h1><p>Attach the domain with <code>launchit apps update APP --domain %s</code>.</p>",
			html.EscapeString(host), html.EscapeString(host))
		return
	}
	w.Header().Set("X-Launchit-App", app)
	r.proxy.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), targetKey{}, target)))
}

// Routes returns domain -> backend count (for status output).
func (r *Router) Routes() map[string]int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := map[string]int{}
	for d, rt := range r.routes {
		out[d] = len(rt.backends)
	}
	return out
}
