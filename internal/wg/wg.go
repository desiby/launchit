// Package wg manages the WireGuard full-mesh between nodes. Each node gets
// a mesh IP (10.211.0.N) and owns a container subnet (10.210.N.0/24); every
// peer's AllowedIPs carry both, so containers on different hosts reach each
// other by IP and internal DNS can hand out container addresses directly.
//
// Keys are generated with crypto/ecdh (X25519, the same curve WireGuard
// uses). Applying the config needs the `wg` and `ip` tools and the kernel
// module; without them the agent writes the config file and logs a warning
// (single-node clusters do not need the mesh).
package wg

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const DefaultPort = 51820

// Key is a WireGuard keypair (base64, as wg(8) prints them).
type Key struct {
	Private string
	Public  string
}

// LoadOrCreateKey reads a private key from path or creates one.
func LoadOrCreateKey(path string) (Key, error) {
	if b, err := os.ReadFile(path); err == nil {
		return KeyFromPrivate(strings.TrimSpace(string(b)))
	}
	pk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return Key{}, err
	}
	k := Key{Private: base64.StdEncoding.EncodeToString(pk.Bytes()), Public: base64.StdEncoding.EncodeToString(pk.PublicKey().Bytes())}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Key{}, err
	}
	return k, os.WriteFile(path, []byte(k.Private+"\n"), 0o600)
}

// KeyFromPrivate derives the public key.
func KeyFromPrivate(priv string) (Key, error) {
	raw, err := base64.StdEncoding.DecodeString(priv)
	if err != nil || len(raw) != 32 {
		return Key{}, fmt.Errorf("invalid WireGuard private key")
	}
	pk, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return Key{}, err
	}
	return Key{Private: priv, Public: base64.StdEncoding.EncodeToString(pk.PublicKey().Bytes())}, nil
}

// Peer is one remote node.
type Peer struct {
	Name       string   `json:"name"`
	PublicKey  string   `json:"public_key"`
	Endpoint   string   `json:"endpoint"`
	AllowedIPs []string `json:"allowed_ips"`
	Subnet     string   `json:"subnet"`
}

// Render produces a wg(8) setconf-compatible configuration.
func Render(k Key, port int, peers []Peer) string {
	sort.Slice(peers, func(i, j int) bool { return peers[i].Name < peers[j].Name })
	var b strings.Builder
	fmt.Fprintf(&b, "[Interface]\nPrivateKey = %s\nListenPort = %d\n", k.Private, port)
	for _, p := range peers {
		fmt.Fprintf(&b, "\n# %s\n[Peer]\nPublicKey = %s\n", p.Name, p.PublicKey)
		if p.Endpoint != "" {
			fmt.Fprintf(&b, "Endpoint = %s\n", p.Endpoint)
		}
		fmt.Fprintf(&b, "AllowedIPs = %s\nPersistentKeepalive = 25\n", strings.Join(p.AllowedIPs, ", "))
	}
	return b.String()
}

// Available reports whether this host can apply WireGuard configs.
func Available() bool {
	_, e1 := exec.LookPath("wg")
	_, e2 := exec.LookPath("ip")
	return e1 == nil && e2 == nil
}

// Apply brings up iface with meshIP and the given peers, and routes each
// peer's container subnet over the tunnel.
func Apply(iface, meshIP string, conf string, peers []Peer) error {
	run := func(args ...string) error {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := exec.Command("ip", "link", "show", iface).Run(); err != nil {
		if kerr := run("ip", "link", "add", iface, "type", "wireguard"); kerr != nil {
			// No kernel module: fall back to the userspace implementation.
			if _, lerr := exec.LookPath("wireguard-go"); lerr != nil {
				return fmt.Errorf("%v (and wireguard-go is not installed for a userspace fallback)", kerr)
			}
			if err := run("wireguard-go", iface); err != nil {
				return err
			}
		}
	}
	f, err := os.CreateTemp("", "lit-wg-*.conf")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	f.WriteString(conf)
	f.Close()
	if err := run("wg", "setconf", iface, f.Name()); err != nil {
		return err
	}
	if err := run("ip", "addr", "replace", meshIP+"/16", "dev", iface); err != nil {
		return err
	}
	if err := run("ip", "link", "set", iface, "up"); err != nil {
		return err
	}
	for _, p := range peers {
		if p.Subnet != "" {
			if err := run("ip", "route", "replace", p.Subnet, "dev", iface); err != nil {
				return err
			}
		}
	}
	// Docker's FORWARD policy drops traffic arriving from other interfaces;
	// allow mesh traffic into container networks.
	if _, err := exec.LookPath("iptables"); err == nil {
		if exec.Command("iptables", "-C", "DOCKER-USER", "-i", iface, "-j", "ACCEPT").Run() != nil {
			run("iptables", "-I", "DOCKER-USER", "-i", iface, "-j", "ACCEPT")
		}
	}
	return nil
}
