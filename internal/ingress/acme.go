package ingress

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// ACMEConfig enables automatic HTTPS certificates (Let's Encrypt by default).
type ACMEConfig struct {
	Email     string
	Directory string // ACME directory URL; "" = Let's Encrypt production
	CAFile    string // extra CA bundle to trust the directory (e.g. a test CA like Pebble)
}

// apiCache is an autocert.Cache stored in the control plane, so every
// ingress node shares account keys, certificates and HTTP-01 tokens: a
// challenge started on one node can be answered by any other.
type apiCache struct {
	server, token string
	hc            *http.Client
}

func (c *apiCache) req(ctx context.Context, method, key string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.server+"/v1/agent/certs?key="+url.QueryEscape(key), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.hc.Do(req)
}

func (c *apiCache) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := c.req(ctx, "GET", key, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, autocert.ErrCacheMiss
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cert cache: %s", resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func (c *apiCache) Put(ctx context.Context, key string, data []byte) error {
	resp, err := c.req(ctx, "PUT", key, data)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("cert cache: %s", resp.Status)
	}
	return nil
}

func (c *apiCache) Delete(ctx context.Context, key string) error {
	resp, err := c.req(ctx, "DELETE", key, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// caTransport trusts an extra CA bundle, loaded on first use so the
// ingress can start before the file exists.
type caTransport struct {
	file string
	mu   sync.Mutex
	rt   http.RoundTripper
}

func (t *caTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	if t.rt == nil {
		pem, err := os.ReadFile(t.file)
		if err != nil {
			t.mu.Unlock()
			return nil, fmt.Errorf("ACME CA bundle: %w", err)
		}
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			t.mu.Unlock()
			return nil, fmt.Errorf("ACME CA bundle %s: no certificates found", t.file)
		}
		t.rt = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: pool}}
	}
	rt := t.rt
	t.mu.Unlock()
	return rt.RoundTrip(req)
}

// publiclyCertifiable reports whether a public CA could issue for host.
// Single-label names, IP addresses and reserved or local-only suffixes
// (RFC 6761, RFC 6762, ICANN's .internal, RFC 8375) are served over plain
// HTTP instead of triggering doomed ACME orders.
func publiclyCertifiable(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if !strings.Contains(h, ".") || net.ParseIP(h) != nil {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".invalid", ".home.arpa", ".lan"} {
		if strings.HasSuffix(h, suffix) {
			return false
		}
	}
	return true
}

func isACMEValidation(hello *tls.ClientHelloInfo) bool {
	for _, p := range hello.SupportedProtos {
		if p == "acme-tls/1" {
			return true
		}
	}
	return false
}

// orderLocation makes the ACME client work with servers that omit the
// order's Location header on the finalize response (RFC 8555 does not
// require it; Pebble omits it, Let's Encrypt sends it). It remembers each
// order's URL from the new-order response and fills in a missing Location
// when that order's finalize URL is posted to.
type orderLocation struct {
	rt     http.RoundTripper
	mu     sync.Mutex
	orders map[string]string // finalize URL -> order URL
}

func (t *orderLocation) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.rt.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	loc := resp.Header.Get("Location")
	if loc != "" && strings.Contains(resp.Header.Get("Content-Type"), "json") {
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if rerr == nil {
			var o struct {
				Finalize string `json:"finalize"`
			}
			if json.Unmarshal(body, &o) == nil && o.Finalize != "" {
				t.mu.Lock()
				t.orders[o.Finalize] = loc
				t.mu.Unlock()
			}
		}
	} else if loc == "" && req.Method == http.MethodPost {
		t.mu.Lock()
		order, ok := t.orders[req.URL.String()]
		t.mu.Unlock()
		if ok {
			resp.Header.Set("Location", order)
		}
	}
	return resp, nil
}

// EnableACME configures automatic certificates for every domain routed to
// an app. It returns the TLS config for the HTTPS listener and the handler
// for the HTTP listener (ACME challenges, then redirect-or-serve).
func (r *Router) EnableACME(cfg ACMEConfig) (*tls.Config, http.Handler) {
	hc := &http.Client{Timeout: 30 * time.Second}
	client := &acme.Client{DirectoryURL: cfg.Directory}
	if client.DirectoryURL == "" {
		client.DirectoryURL = acme.LetsEncryptURL
	}
	var base http.RoundTripper = http.DefaultTransport
	if cfg.CAFile != "" {
		base = &caTransport{file: cfg.CAFile}
	}
	client.HTTPClient = &http.Client{Timeout: 60 * time.Second, Transport: &orderLocation{rt: base, orders: map[string]string{}}}
	m := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		Email:  cfg.Email,
		Cache:  &apiCache{server: r.ServerURL, token: r.Token, hc: hc},
		Client: client,
		HostPolicy: func(_ context.Context, host string) error {
			if !publiclyCertifiable(host) {
				return fmt.Errorf("%s cannot get a public certificate", host)
			}
			r.mu.RLock()
			_, ok := r.routes[host]
			r.mu.RUnlock()
			if !ok {
				return fmt.Errorf("no app serves %s", host)
			}
			return nil
		},
	}
	r.acme = m
	tlsCfg := m.TLSConfig()
	get := tlsCfg.GetCertificate
	tlsCfg.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		c, err := get(hello)
		// A TLS-ALPN-01 validation handshake gets a challenge certificate,
		// not a real one; it must not switch on HTTPS redirects.
		if err == nil && hello.ServerName != "" && !isACMEValidation(hello) {
			r.tlsReady.Store(strings.ToLower(hello.ServerName), true)
		}
		return c, err
	}
	tlsCfg.MinVersion = tls.VersionTLS12
	return tlsCfg, m.HTTPHandler(http.HandlerFunc(r.redirectOrServe))
}

// redirectOrServe sends HTTP clients to HTTPS once the host has a
// certificate, and serves plain HTTP until then.
func (r *Router) redirectOrServe(w http.ResponseWriter, req *http.Request) {
	host := strings.ToLower(req.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if _, ok := r.tlsReady.Load(host); ok && r.Redirect {
		target := "https://" + host
		if r.HTTPSPort != "" && r.HTTPSPort != "443" {
			target += ":" + r.HTTPSPort
		}
		http.Redirect(w, req, target+req.URL.RequestURI(), http.StatusPermanentRedirect)
		return
	}
	r.ServeHTTP(w, req)
}

// prefetchCerts obtains certificates for routed domains ahead of the first
// HTTPS request, retrying failures every 10 minutes.
func (r *Router) prefetchCerts(ctx context.Context) {
	failed := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		if r.acme == nil {
			continue
		}
		r.mu.RLock()
		var hosts []string
		for d := range r.routes {
			hosts = append(hosts, d)
		}
		r.mu.RUnlock()
		for _, h := range hosts {
			if _, ok := r.tlsReady.Load(h); ok || !publiclyCertifiable(h) {
				continue
			}
			if t, ok := failed[h]; ok && time.Since(t) < 10*time.Minute {
				continue
			}
			hello := &tls.ClientHelloInfo{
				ServerName:        h,
				SupportedCurves:   []tls.CurveID{tls.CurveP256},
				SignatureSchemes:  []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
				CipherSuites:      []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
				SupportedVersions: []uint16{tls.VersionTLS13, tls.VersionTLS12},
			}
			if _, err := r.acme.GetCertificate(hello); err != nil {
				failed[h] = time.Now()
				r.Log.Warn("certificate not obtained; retrying in 10m", "domain", h, "err", err)
				continue
			}
			delete(failed, h)
			r.tlsReady.Store(h, true)
			r.Log.Info("certificate ready", "domain", h)
		}
	}
}

// StartACME runs background certificate prefetching.
func (r *Router) StartACME(ctx context.Context) { go r.prefetchCerts(ctx) }
