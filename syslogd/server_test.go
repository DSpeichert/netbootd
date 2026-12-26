package syslogd

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/store"
)

// start runs a server on loopback ports with a manifest for 127.0.0.1.
func start(t *testing.T, opts ...func(*Server)) (*Server, *events.Journal) {
	t.Helper()
	st, err := store.NewMemoryStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.ManifestFromYaml([]byte("id: lo\nipv4: 127.0.0.1/8\nmac: [02:00:00:00:00:01]\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutManifest(m); err != nil {
		t.Fatal(err)
	}
	s, _ := NewServer(st)
	s.Events = events.New(0)
	for _, o := range opts {
		o(s)
	}
	if err := s.ListenUDP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if err := s.ListenTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { s.Serve(); close(done) }()
	t.Cleanup(func() {
		s.Close()
		<-done
	})
	return s, s.Events
}

// waitFor waits until the journal holds a syslog event with message msg.
func waitFor(t *testing.T, j *events.Journal, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var after uint64
	for {
		list, next := j.Wait(ctx, events.Filter{Manifest: "lo", After: after, Types: []string{events.TypeSyslog}})
		for _, e := range list {
			if e.Message == msg {
				return
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("no syslog event %q", msg)
		}
		after = next
	}
}

// Inputs that panicked go-syslog's parser or octet-count splitter, which
// took the whole process down.
var crashers = []string{
	"<1>",
	"<13>",
	"<13>Jan  2 15:04:05 host",
	"-2 x",
	"-1 x",
	"0 x",
	"9223372036854775807 x",
	"99999999999999999999999 x",
	"<",
	"<999999999999>",
}

func TestServer_MalformedUDP(t *testing.T) {
	s, j := start(t)
	c, err := net.Dial("udp", s.udp[0].LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, in := range crashers {
		c.Write([]byte(in))
	}
	// Still up, and still attributing messages.
	c.Write([]byte("<13>Jan  2 15:04:05 host app: still alive"))
	waitFor(t, j, "still alive")
	c.Write([]byte("11 <13>1 - - -"))
	c.Write([]byte("<14>1 2024-01-01T00:00:00Z host app - - - rfc5424 ok"))
	waitFor(t, j, "rfc5424 ok")
}

func TestServer_MalformedTCP(t *testing.T) {
	s, j := start(t)
	addr := s.tcp[0].Addr().String()
	for _, in := range crashers {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte(in + "\n"))
		c.Close()
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	msg := "<13>Jan  2 15:04:05 host app: framed"
	c.Write([]byte(strconv.Itoa(len(msg)) + " " + msg))
	c.Write([]byte("<13>Jan  2 15:04:05 host app: by line\n"))
	waitFor(t, j, "framed")
	waitFor(t, j, "by line")
}

func TestServer_TCPIdleTimeout(t *testing.T) {
	s, _ := start(t, func(s *Server) { s.idleTimeout = 200 * time.Millisecond })
	c, err := net.Dial("tcp", s.tcp[0].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bufio.NewReader(c).ReadByte(); err != io.EOF {
		t.Fatalf("idle connection: got %v, want EOF from the server closing it", err)
	}
}

func TestServer_TCPConnectionCap(t *testing.T) {
	s, _ := start(t)
	addr := s.tcp[0].Addr().String()
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := 0; i < DefaultMaxConnsPerIP; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	// Wait until the server holds them all.
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		n := s.conns["127.0.0.1"]
		s.mu.Unlock()
		if n == DefaultMaxConnsPerIP {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server holds %d connections, want %d", n, DefaultMaxConnsPerIP)
		}
		time.Sleep(10 * time.Millisecond)
	}
	extra, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bufio.NewReader(extra).ReadByte(); err != io.EOF {
		t.Fatalf("connection over the per-IP cap: got %v, want EOF", err)
	}
	// Closing one frees a slot.
	conns[0].Close()
	conns = conns[1:]
	deadline = time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		n := s.conns["127.0.0.1"]
		s.mu.Unlock()
		if n < DefaultMaxConnsPerIP {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closed connection's slot never freed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSplitFrame(t *testing.T) {
	for _, tc := range []struct {
		in    string
		atEOF bool
		adv   int
		tok   string
		err   bool
	}{
		{"5 hello rest", false, 7, "hello", false},
		{"5 hel", false, 0, "", false},
		{"5 hel", true, 5, "hel", false},
		{"0 x", true, 0, "", true},
		{"-2 x", true, 4, "-2 x", false}, // not digits: a line
		{"9223372036854775807 x", true, 0, "", true},
		{"65537 x", true, 0, "", true},
		{"<13>msg\nnext", false, 8, "<13>msg", false},
	} {
		adv, tok, err := splitFrame([]byte(tc.in), tc.atEOF)
		if (err != nil) != tc.err || adv != tc.adv || string(tok) != tc.tok {
			t.Errorf("splitFrame(%q, %v) = %d, %q, %v; want %d, %q, err=%v", tc.in, tc.atEOF, adv, tok, err, tc.adv, tc.tok, tc.err)
		}
	}
}

// An octet-counted message of the largest size allowed gets through.
func TestServer_TCPLargestFrame(t *testing.T) {
	s, j := start(t)
	c, err := net.Dial("tcp", s.tcp[0].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	head := "<13>Jan  2 15:04:05 host app: big "
	msg := head + string(bytes.Repeat([]byte("x"), maxMessage-len(head)))
	c.Write([]byte(strconv.Itoa(len(msg)) + " " + msg))
	c.Write([]byte("<13>Jan  2 15:04:05 host app: after big\n"))
	waitFor(t, j, "after big")
}
