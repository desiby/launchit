package dns

import (
	"net"
	"testing"
)

func TestHandle(t *testing.T) {
	s := New("internal", nil)
	s.Set(map[string][]string{"web.shop.internal": {"10.210.1.5", "10.210.2.7"}})
	rc, ips := ParseAnswers(s.Handle(BuildQuery(7, "web.shop.internal")))
	if rc != 0 || len(ips) != 2 || ips[0].String() != "10.210.1.5" {
		t.Fatalf("rc=%d ips=%v", rc, ips)
	}
	rc, ips = ParseAnswers(s.Handle(BuildQuery(8, "WEB.Shop.Internal.")))
	if rc != 0 || len(ips) != 2 {
		t.Fatalf("case-insensitive: rc=%d ips=%v", rc, ips)
	}
	rc, _ = ParseAnswers(s.Handle(BuildQuery(9, "nope.shop.internal")))
	if rc != 3 {
		t.Fatalf("expected NXDOMAIN, got %d", rc)
	}
	rc, ips = ParseAnswers(s.Handle(BuildQuery(10, "shop.internal")))
	if rc != 0 || len(ips) != 0 {
		t.Fatalf("parent name should be NOERROR/empty, got %d %v", rc, ips)
	}

	// per-project scoping
	s.Set(map[string][]string{"web.shop.internal": {"10.210.1.5"}, "db.other.internal": {"10.210.2.9"}})
	s.SetClients(map[string]string{"10.210.1.5": "shop", "10.210.2.9": "other"})
	if rc, ips := ParseAnswers(s.HandleFrom(BuildQuery(11, "web.shop.internal"), net.ParseIP("10.210.1.5"))); rc != 0 || len(ips) != 1 {
		t.Fatalf("same project: rc=%d ips=%v", rc, ips)
	}
	if rc, _ := ParseAnswers(s.HandleFrom(BuildQuery(12, "db.other.internal"), net.ParseIP("10.210.1.5"))); rc != 3 {
		t.Fatalf("cross-project lookup should be NXDOMAIN, got %d", rc)
	}
	if rc, ips := ParseAnswers(s.HandleFrom(BuildQuery(13, "db.other.internal"), net.ParseIP("172.17.0.1"))); rc != 0 || len(ips) != 1 {
		t.Fatalf("unknown client (host) should resolve: rc=%d ips=%v", rc, ips)
	}
}
