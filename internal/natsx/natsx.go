// Package natsx wraps the official NATS client (github.com/nats-io/nats.go)
// and an embedded NATS server (github.com/nats-io/nats-server/v2) behind
// the small API launchit uses for its event bus.
//
// A single control plane runs the embedded server so it needs no extra
// services; production clusters can point --nats-url at an external NATS
// cluster instead.
package natsx

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// Msg is a received message.
type Msg struct {
	Subject string
	Reply   string
	Data    []byte
}

// Handler processes a message.
type Handler func(*Msg)

// Match reports whether subject matches pattern (NATS wildcard semantics).
func Match(pattern, subject string) bool {
	p := strings.Split(pattern, ".")
	s := strings.Split(subject, ".")
	for i, tok := range p {
		if tok == ">" {
			return len(s) > i
		}
		if i >= len(s) {
			return false
		}
		if tok != "*" && tok != s[i] {
			return false
		}
	}
	return len(p) == len(s)
}

// ---------------------------------------------------------------------------
// Client

// Conn is a reconnecting NATS connection.
type Conn struct {
	nc  *nats.Conn
	log *slog.Logger
}

// Connect dials url (nats://[token@]host:port) and keeps reconnecting
// forever. It waits up to 10s for the first connection; on timeout it
// returns the (still retrying) connection together with an error.
func Connect(url, name string, log *slog.Logger) (*Conn, error) {
	if log == nil {
		log = slog.Default()
	}
	nc, err := nats.Connect(url,
		nats.Name(name),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(time.Second),
		nats.RetryOnFailedConnect(true),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				log.Warn("event bus connection lost", "err", err)
			}
		}),
		nats.ReconnectHandler(func(c *nats.Conn) { log.Info("event bus reconnected", "url", c.ConnectedUrlRedacted()) }),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) { log.Warn("event bus error", "err", err) }),
	)
	if err != nil {
		return nil, err
	}
	c := &Conn{nc: nc, log: log}
	deadline := time.Now().Add(10 * time.Second)
	for !nc.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !nc.IsConnected() {
		return c, fmt.Errorf("natsx: could not connect to the event bus (will keep retrying): %v", nc.LastError())
	}
	return c, nil
}

// Publish sends data on subject (buffered while reconnecting).
func (c *Conn) Publish(subject string, data []byte) error { return c.nc.Publish(subject, data) }

// PublishJSON marshals v and publishes it.
func (c *Conn) PublishJSON(subject string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Publish(subject, b)
}

// Subscription can be cancelled.
type Subscription struct{ s *nats.Subscription }

func (s *Subscription) Unsubscribe() { s.s.Unsubscribe() }

func (c *Conn) wrap(h Handler) nats.MsgHandler {
	return func(m *nats.Msg) {
		defer func() {
			if r := recover(); r != nil {
				c.log.Error("event handler panic", "subject", m.Subject, "panic", r)
			}
		}()
		h(&Msg{Subject: m.Subject, Reply: m.Reply, Data: m.Data})
	}
}

// Subscribe registers h for subject (wildcards allowed).
func (c *Conn) Subscribe(subject string, h Handler) (*Subscription, error) {
	s, err := c.nc.Subscribe(subject, c.wrap(h))
	if err != nil {
		return nil, err
	}
	return &Subscription{s: s}, nil
}

// QueueSubscribe load-balances messages among a queue group.
func (c *Conn) QueueSubscribe(subject, queue string, h Handler) (*Subscription, error) {
	s, err := c.nc.QueueSubscribe(subject, queue, c.wrap(h))
	if err != nil {
		return nil, err
	}
	return &Subscription{s: s}, nil
}

// Close shuts the connection down permanently.
func (c *Conn) Close() { c.nc.Close() }

// ---------------------------------------------------------------------------
// Embedded server

// Server runs nats-server in-process with token authentication.
type Server struct {
	Token string
	log   *slog.Logger

	mu sync.Mutex
	ns *server.Server
}

func NewServer(token string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{Token: token, log: log}
}

// ListenAndServe starts the server on addr ("host:port" or ":port") and
// blocks until Close.
func (s *Server) ListenAndServe(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return err
	}
	if host == "" {
		host = "0.0.0.0"
	}
	ns, err := server.NewServer(&server.Options{
		ServerName:    "launchit",
		Host:          host,
		Port:          port,
		Authorization: s.Token,
		MaxPayload:    1 << 20,
		NoSigs:        true,
		NoLog:         true,
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ns = ns
	s.mu.Unlock()
	ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		ns.Shutdown()
		return fmt.Errorf("embedded NATS server did not start on %s", addr)
	}
	s.log.Info("embedded NATS server listening", "addr", addr)
	ns.WaitForShutdown()
	return nil
}

// Close stops the server.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ns != nil {
		s.ns.Shutdown()
	}
}
