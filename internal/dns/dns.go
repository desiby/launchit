// Package dns is the internal service-discovery DNS server run by each node
// agent. It answers A queries for <app>.<project>.<domain> with the IPs of
// ready containers anywhere in the cluster (routable over the WireGuard
// mesh) and forwards everything else to the host's upstream resolver.
package dns

import (
	"bufio"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

type Server struct {
	Domain   string // e.g. "internal"
	Upstream string // host:port; empty = read /etc/resolv.conf
	Log      *slog.Logger

	mu      sync.RWMutex
	records map[string][]net.IP
	clients map[string]string // container IP -> project (nil = no scoping)
	conn    *net.UDPConn
}

// SetClients enables per-project scoping: a query from a known container
// IP for another project's name gets NXDOMAIN. nil disables scoping.
func (s *Server) SetClients(m map[string]string) {
	s.mu.Lock()
	s.clients = m
	s.mu.Unlock()
}

// projectOf extracts <project> from [slot.]app.project.domain.
func (s *Server) projectOf(name string) string {
	rest := strings.TrimSuffix(name, "."+s.Domain)
	if i := strings.LastIndex(rest, "."); i >= 0 {
		return rest[i+1:]
	}
	return ""
}

func New(domain string, log *slog.Logger) *Server {
	return &Server{Domain: strings.Trim(strings.ToLower(domain), "."), Log: log, records: map[string][]net.IP{}}
}

// Set replaces the record table (name -> IPv4 strings).
func (s *Server) Set(recs map[string][]string) {
	m := make(map[string][]net.IP, len(recs))
	for name, ips := range recs {
		for _, ip := range ips {
			if p := net.ParseIP(ip).To4(); p != nil {
				m[strings.ToLower(strings.TrimSuffix(name, "."))] = append(m[strings.ToLower(strings.TrimSuffix(name, "."))], p)
			}
		}
	}
	s.mu.Lock()
	s.records = m
	s.mu.Unlock()
}

// Lookup returns the IPs for name (used by tests and the ingress).
func (s *Server) Lookup(name string) []net.IP {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.records[strings.ToLower(strings.TrimSuffix(name, "."))]
}

// UpstreamFromResolvConf returns the first nameserver in /etc/resolv.conf.
func UpstreamFromResolvConf() string {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return "1.1.1.1:53"
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) >= 2 && fs[0] == "nameserver" {
			return net.JoinHostPort(fs[1], "53")
		}
	}
	return "1.1.1.1:53"
}

// ListenAndServe serves UDP DNS on addr until Close.
func (s *Server) ListenAndServe(addr string) error {
	if s.Upstream == "" {
		s.Upstream = UpstreamFromResolvConf()
	}
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return err
	}
	c, err := net.ListenUDP("udp", ua)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.conn = c
	s.mu.Unlock()
	buf := make([]byte, 1500)
	for {
		n, from, err := c.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		pkt := append([]byte(nil), buf[:n]...)
		go func() {
			if resp := s.HandleFrom(pkt, from.IP); resp != nil {
				c.WriteToUDP(resp, from)
			}
		}()
	}
}

func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		s.conn.Close()
	}
}

const (
	typeA   = 1
	typeANY = 255
)

// Handle answers one DNS query packet from an unknown client.
func (s *Server) Handle(q []byte) []byte { return s.HandleFrom(q, nil) }

// HandleFrom answers one DNS query packet from the given client address.
func (s *Server) HandleFrom(q []byte, from net.IP) []byte {
	if len(q) < 12 || binary.BigEndian.Uint16(q[4:]) != 1 {
		return nil
	}
	name, end, ok := parseName(q, 12)
	if !ok || end+4 > len(q) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[end:])
	question := q[12 : end+4]
	lname := strings.ToLower(name)
	if lname != s.Domain && !strings.HasSuffix(lname, "."+s.Domain) {
		return s.forward(q)
	}
	ips := s.Lookup(lname)
	rcode := uint16(0)
	if ips == nil && !s.hasSubdomain(lname) {
		rcode = 3 // NXDOMAIN
	}
	if from != nil {
		s.mu.RLock()
		clientProject, known := s.clients[from.String()]
		s.mu.RUnlock()
		if known && ips != nil && s.projectOf(lname) != clientProject {
			ips, rcode = nil, 3 // other projects' services are invisible
		}
	}
	var answers []net.IP
	if qtype == typeA || qtype == typeANY {
		answers = ips
	}
	resp := make([]byte, 12, 12+len(question)+16*len(answers))
	copy(resp, q[:2])
	flags := uint16(0x8400) | (binary.BigEndian.Uint16(q[2:]) & 0x0100) | 0x0080 | rcode // QR AA RD(copied) RA
	binary.BigEndian.PutUint16(resp[2:], flags)
	binary.BigEndian.PutUint16(resp[4:], 1)
	binary.BigEndian.PutUint16(resp[6:], uint16(len(answers)))
	resp = append(resp, question...)
	for _, ip := range answers {
		resp = append(resp, 0xC0, 0x0C, 0, typeA, 0, 1, 0, 0, 0, 5, 0, 4)
		resp = append(resp, ip...)
	}
	return resp
}

func (s *Server) hasSubdomain(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k := range s.records {
		if strings.HasSuffix(k, "."+name) {
			return true
		}
	}
	return false
}

func (s *Server) forward(q []byte) []byte {
	c, err := net.DialTimeout("udp", s.Upstream, 2*time.Second)
	if err != nil {
		return servfail(q)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(q); err != nil {
		return servfail(q)
	}
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		return servfail(q)
	}
	return buf[:n]
}

func servfail(q []byte) []byte {
	r := append([]byte(nil), q...)
	binary.BigEndian.PutUint16(r[2:], 0x8182)
	return r
}

func parseName(b []byte, off int) (string, int, bool) {
	var labels []string
	for off < len(b) {
		l := int(b[off])
		if l == 0 {
			return strings.Join(labels, "."), off + 1, true
		}
		if l&0xC0 != 0 || off+1+l > len(b) {
			return "", 0, false // compression pointers never appear in questions we accept
		}
		labels = append(labels, string(b[off+1:off+1+l]))
		off += 1 + l
	}
	return "", 0, false
}

// BuildQuery builds an A query (for tests and health tooling).
func BuildQuery(id uint16, name string) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b, id)
	binary.BigEndian.PutUint16(b[2:], 0x0100)
	binary.BigEndian.PutUint16(b[4:], 1)
	for _, l := range strings.Split(strings.Trim(name, "."), ".") {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0, 0, typeA, 0, 1)
}

// ParseAnswers extracts A records from a response built by Handle.
func ParseAnswers(resp []byte) (rcode int, ips []net.IP) {
	if len(resp) < 12 {
		return -1, nil
	}
	rcode = int(binary.BigEndian.Uint16(resp[2:]) & 0xF)
	an := int(binary.BigEndian.Uint16(resp[6:]))
	_, off, ok := parseName(resp, 12)
	if !ok {
		return rcode, nil
	}
	off += 4
	for i := 0; i < an && off+16 <= len(resp); i++ {
		ips = append(ips, net.IP(resp[off+12:off+16]))
		off += 16
	}
	return rcode, ips
}
