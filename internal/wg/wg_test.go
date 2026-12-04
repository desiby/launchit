package wg

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestKeysAndRender(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wg.key")
	k1, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := LoadOrCreateKey(path)
	if err != nil || k1 != k2 {
		t.Fatalf("key not persisted: %v", err)
	}
	if len(k1.Public) != 44 {
		t.Fatalf("unexpected public key %q", k1.Public)
	}
	conf := Render(k1, DefaultPort, []Peer{{Name: "b", PublicKey: "PUB", Endpoint: "1.2.3.4:51820", AllowedIPs: []string{"10.211.0.2/32", "10.210.2.0/24"}}})
	for _, want := range []string{"[Interface]", "ListenPort = 51820", "[Peer]", "AllowedIPs = 10.211.0.2/32, 10.210.2.0/24", "Endpoint = 1.2.3.4:51820"} {
		if !strings.Contains(conf, want) {
			t.Errorf("config missing %q:\n%s", want, conf)
		}
	}
}
