package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// netPolicy is the cluster-wide container address map from the control plane.
type netPolicy struct {
	Isolation     bool                `json:"isolation"`
	ContainerCIDR string              `json:"container_cidr"`
	Projects      map[string][]string `json:"projects"` // project -> container IPs
}

const isoChain = "LIT-ISOLATION"

func projectChain(p string) string {
	h := sha256.Sum256([]byte(p))
	return "LIT-P-" + hex.EncodeToString(h[:4])
}

func ipt(args ...string) (string, error) {
	out, err := exec.Command("iptables", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("iptables %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// ruleset renders the filter rules: established traffic passes; a packet
// from a container jumps to its project's chain, which accepts only
// destinations in the same project; anything else between container
// addresses is dropped. Traffic to/from hosts, the ingress and the
// internet is untouched.
func (p *netPolicy) ruleset() (string, []string) {
	projects := make([]string, 0, len(p.Projects))
	for name := range p.Projects {
		projects = append(projects, name)
	}
	sort.Strings(projects)
	var b strings.Builder
	var chains []string
	b.WriteString("*filter\n:" + isoChain + " - [0:0]\n")
	for _, name := range projects {
		c := projectChain(name)
		chains = append(chains, c)
		b.WriteString(":" + c + " - [0:0]\n")
	}
	b.WriteString("-A " + isoChain + " -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN\n")
	for _, name := range projects {
		for _, ip := range p.Projects[name] {
			fmt.Fprintf(&b, "-A %s -s %s/32 -j %s\n", isoChain, ip, projectChain(name))
		}
	}
	fmt.Fprintf(&b, "-A %s -s %s -d %s -j DROP\n", isoChain, p.ContainerCIDR, p.ContainerCIDR)
	for _, name := range projects {
		for _, ip := range p.Projects[name] {
			fmt.Fprintf(&b, "-A %s -d %s/32 -j ACCEPT\n", projectChain(name), ip)
		}
	}
	b.WriteString("COMMIT\n")
	return b.String(), chains
}

// ensureFirst makes "-j target" the first rule of chain (in table).
func ensureFirst(table, chain string, rule ...string) error {
	listed, err := ipt("-t", table, "-S", chain)
	if err != nil {
		return err
	}
	want := "-A " + chain + " " + strings.Join(rule, " ")
	lines := strings.Split(strings.TrimSpace(listed), "\n")
	if len(lines) > 1 && strings.TrimSpace(lines[1]) == want {
		return nil
	}
	for strings.Contains(listed, want) {
		if _, err := ipt(append([]string{"-t", table, "-D", chain}, rule...)...); err != nil {
			break
		}
		listed, _ = ipt("-t", table, "-S", chain)
	}
	_, err = ipt(append([]string{"-t", table, "-I", chain, "1"}, rule...)...)
	return err
}

// applyNetPolicy enforces per-project isolation on this node. It returns a
// short status for logs and /healthz.
func (a *Agent) applyNetPolicy(ctx context.Context) string {
	var p netPolicy
	if err := a.call(ctx, "GET", "/v1/agent/netpolicy", nil, &p); err != nil {
		return "network policy unavailable: " + err.Error()
	}
	if a.dns != nil {
		m := map[string]string{}
		for proj, ips := range p.Projects {
			for _, ip := range ips {
				m[ip] = proj
			}
		}
		if p.Isolation {
			a.dns.SetClients(m)
		} else {
			a.dns.SetClients(nil)
		}
	}
	if _, err := exec.LookPath("iptables"); err != nil {
		if p.Isolation {
			return "isolation NOT enforced: iptables not found"
		}
		return "isolation disabled"
	}
	// Keep container source addresses across the mesh (no masquerade between
	// container subnets), so receiving nodes can tell which project a packet
	// comes from.
	if err := ensureFirst("nat", "POSTROUTING", "-s", p.ContainerCIDR, "-d", p.ContainerCIDR, "-j", "RETURN"); err != nil {
		a.log.Warn("mesh NAT exemption", "err", err)
	}
	hook := "DOCKER-USER"
	if _, err := ipt("-S", hook); err != nil {
		hook = "FORWARD"
	}
	if !p.Isolation {
		ipt("-D", hook, "-j", isoChain)
		ipt("-F", isoChain)
		a.removeStaleChains(nil)
		return "isolation disabled"
	}
	// Same-node traffic between containers crosses the bridge without
	// hitting iptables unless bridge netfilter is on.
	const brnf = "/proc/sys/net/bridge/bridge-nf-call-iptables"
	if _, err := os.Stat(brnf); err != nil {
		exec.Command("modprobe", "br_netfilter").Run()
	}
	sameNode := true
	if err := os.WriteFile(brnf, []byte("1"), 0o644); err != nil {
		sameNode = false
	}
	rules, chains := p.ruleset()
	sum := sha256.Sum256([]byte(rules))
	key := hex.EncodeToString(sum[:])
	a.mu.Lock()
	unchanged := key == a.policyKey
	a.mu.Unlock()
	if unchanged { // re-apply if something (e.g. a Docker restart) flushed our chain
		if cur, err := ipt("-S", isoChain); err != nil || !strings.Contains(cur, "-j DROP") {
			unchanged = false
		}
	}
	if !unchanged {
		cmd := exec.Command("iptables-restore", "--noflush")
		cmd.Stdin = strings.NewReader(rules)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return fmt.Sprintf("isolation NOT enforced: iptables-restore: %v: %s", err, strings.TrimSpace(out.String()))
		}
		a.removeStaleChains(chains)
		a.mu.Lock()
		a.policyKey = key
		a.mu.Unlock()
	}
	if err := ensureFirst("filter", hook, "-j", isoChain); err != nil {
		return "isolation NOT enforced: " + err.Error()
	}
	n := 0
	for _, ips := range p.Projects {
		n += len(ips)
	}
	if !sameNode {
		return fmt.Sprintf("isolation enforced across nodes for %d projects; same-node isolation unavailable (no bridge netfilter)", len(p.Projects))
	}
	return fmt.Sprintf("isolation enforced: %d projects, %d containers", len(p.Projects), n)
}

func (a *Agent) removeStaleChains(keep []string) {
	out, err := ipt("-S")
	if err != nil {
		return
	}
	k := map[string]bool{}
	for _, c := range keep {
		k[c] = true
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "-N LIT-P-") {
			c := strings.TrimPrefix(line, "-N ")
			if !k[c] {
				ipt("-F", c)
				ipt("-X", c)
			}
		}
	}
}
