package agent

import (
	"strings"
	"testing"
)

func TestRuleset(t *testing.T) {
	p := &netPolicy{Isolation: true, ContainerCIDR: "10.210.0.0/16", Projects: map[string][]string{
		"shop": {"10.210.1.2", "10.210.2.3"}, "blog": {"10.210.1.9"},
	}}
	rules, chains := p.ruleset()
	shop, blog := projectChain("shop"), projectChain("blog")
	if len(chains) != 2 {
		t.Fatalf("chains %v", chains)
	}
	for _, want := range []string{
		"*filter", ":" + isoChain + " - [0:0]", ":" + shop + " - [0:0]",
		"-A " + isoChain + " -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
		"-A " + isoChain + " -s 10.210.2.3/32 -j " + shop,
		"-A " + isoChain + " -s 10.210.1.9/32 -j " + blog,
		"-A " + isoChain + " -s 10.210.0.0/16 -d 10.210.0.0/16 -j DROP",
		"-A " + shop + " -d 10.210.1.2/32 -j ACCEPT",
		"-A " + blog + " -d 10.210.1.9/32 -j ACCEPT", "COMMIT",
	} {
		if !strings.Contains(rules, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, rules)
		}
	}
	// the DROP must come after every per-source jump
	if strings.Index(rules, "-j DROP") < strings.LastIndex(rules, "-A "+isoChain+" -s 10.210.1.9/32") {
		t.Error("DROP precedes a project jump")
	}
	if strings.Contains(rules, "-A "+shop+" -d 10.210.1.9/32") {
		t.Error("shop may reach blog")
	}
}
