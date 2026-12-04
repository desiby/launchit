package ingress

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOrderLocationFillsMissingHeader(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/new-order":
			w.Header().Set("Location", srv.URL+"/my-order/1")
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"status":"pending","finalize":"%s/finalize-order/1"}`, srv.URL)
		case "/finalize-order/1": // like Pebble: no Location header
			fmt.Fprint(w, `{"status":"processing"}`)
		}
	}))
	defer srv.Close()
	c := &http.Client{Transport: &orderLocation{rt: http.DefaultTransport, orders: map[string]string{}}}
	resp, err := c.Post(srv.URL+"/new-order", "application/jose+json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = c.Post(srv.URL+"/finalize-order/1", "application/jose+json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Location"); got != srv.URL+"/my-order/1" {
		t.Fatalf("Location = %q, want the order URL", got)
	}
}

func TestValidationHandshakeDetected(t *testing.T) {
	if !isACMEValidation(&tls.ClientHelloInfo{SupportedProtos: []string{"acme-tls/1"}}) {
		t.Fatal("acme-tls/1 hello not detected")
	}
	if isACMEValidation(&tls.ClientHelloInfo{SupportedProtos: []string{"h2", "http/1.1"}}) {
		t.Fatal("normal hello flagged as validation")
	}
}

func TestPubliclyCertifiable(t *testing.T) {
	for host, want := range map[string]bool{
		"app.example.com": true, "web.launchit.test": true, "shop.co.uk.": true,
		"web.localhost": false, "printer.local": false, "db.default.internal": false,
		"nas.home.arpa": false, "router.lan": false, "localhost": false, "10.0.0.5": false,
	} {
		if got := publiclyCertifiable(host); got != want {
			t.Errorf("publiclyCertifiable(%q) = %v, want %v", host, got, want)
		}
	}
}
