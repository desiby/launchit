package natsx

import (
	"net"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		p, s string
		ok   bool
	}{
		{"app.created", "app.created", true},
		{"app.*", "app.created", true},
		{"app.*", "app.created.x", false},
		{"app.>", "app.created.x", true},
		{">", "a", true},
		{"node.*.joined", "node.n1.joined", true},
		{"app.>", "app", false},
	}
	for _, c := range cases {
		if Match(c.p, c.s) != c.ok {
			t.Errorf("Match(%q,%q) != %v", c.p, c.s, c.ok)
		}
	}
}

func TestBrokerRoundTrip(t *testing.T) {
	srv := NewServer("secret", nil)
	go srv.ListenAndServe("127.0.0.1:14222")
	defer srv.Close()
	for i := 0; i < 100; i++ { // wait for the embedded server
		if c, err := net.Dial("tcp", "127.0.0.1:14222"); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if bad, err := Connect("nats://wrong@127.0.0.1:14222", "bad", nil); err == nil {
		t.Fatal("expected auth failure")
	} else if bad != nil {
		bad.Close()
	}
	c, err := Connect("nats://secret@127.0.0.1:14222", "t", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	got := make(chan string, 4)
	c.Subscribe("app.>", func(m *Msg) { got <- m.Subject + ":" + string(m.Data) })
	time.Sleep(50 * time.Millisecond)
	c.Publish("app.created", []byte("hello\r\nworld"))
	select {
	case v := <-got:
		if v != "app.created:hello\r\nworld" {
			t.Fatalf("got %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout")
	}
}
