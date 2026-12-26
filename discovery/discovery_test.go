package discovery

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func fakeClock(r *Registry) func(time.Duration) {
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return t }
	return func(d time.Duration) { t = t.Add(d) }
}

func TestSeenMergesAndOrders(t *testing.T) {
	r := New(0)
	tick := fakeClock(r)
	r.Seen(Client{MAC: "aa", MessageType: "DISCOVER", Hostname: "first", VendorClass: "PXEClient:Arch:00007"})
	tick(time.Second)
	r.Seen(Client{MAC: "bb", MessageType: "DISCOVER"})
	tick(time.Second)
	r.Seen(Client{MAC: "aa", MessageType: "REQUEST", UserClass: "iPXE"})

	list := r.List()
	if len(list) != 2 || list[0].MAC != "aa" || list[1].MAC != "bb" {
		t.Fatalf("order: %+v", list)
	}
	a := list[0]
	if a.Count != 2 || a.MessageType != "REQUEST" || a.Hostname != "first" || a.VendorClass != "PXEClient:Arch:00007" ||
		a.UserClass != "iPXE" || !a.LastSeen.After(a.FirstSeen) || !a.PXE() || list[1].PXE() {
		t.Fatalf("merged: %+v", a)
	}
}

func TestLimitEvictsLeastRecent(t *testing.T) {
	r := New(2)
	tick := fakeClock(r)
	for _, mac := range []string{"a", "b", "a", "c"} {
		r.Seen(Client{MAC: mac})
		tick(time.Second)
	}
	if _, ok := r.Get("b"); ok {
		t.Fatal("b should have been evicted")
	}
	if _, ok := r.Get("a"); !ok {
		t.Fatal("a was seen again and should be kept")
	}
	if n := len(r.List()); n != 2 {
		t.Fatalf("%d clients", n)
	}
}

func TestCleanAndForget(t *testing.T) {
	r := New(0)
	r.Seen(Client{MAC: "aa", Hostname: "bad\x00\x1b[31mname\xff" + strings.Repeat("é", 200)})
	c, _ := r.Get("aa")
	if strings.ContainsAny(c.Hostname, "\x00\x1b") || len(c.Hostname) > maxValueBytes || !strings.HasPrefix(c.Hostname, "bad[31mname\uFFFD") {
		t.Fatalf("hostname %q (%d bytes)", c.Hostname, len(c.Hostname))
	}
	r.Forget("aa")
	if _, ok := r.Get("aa"); ok {
		t.Fatal("not forgotten")
	}
	var nilReg *Registry
	nilReg.Seen(Client{MAC: "x"})
	nilReg.Forget("x")
	if len(nilReg.List()) != 0 {
		t.Fatal("nil registry")
	}
}

func TestConcurrent(t *testing.T) {
	r := New(16)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				r.Seen(Client{MAC: string(rune('a' + (g*7+i)%40))})
				r.List()
				r.Forget(string(rune('a' + i%40)))
			}
		}(g)
	}
	wg.Wait()
	if n := len(r.List()); n > 16 {
		t.Fatalf("%d clients over the limit", n)
	}
}

func TestCleanDropsTerminalControls(t *testing.T) {
	r := New(4)
	r.Seen(Client{MAC: "52:54:00:00:00:01", Hostname: "a\u009b31mred\u202eb\u2028c\u200bd\x1b[0m"})
	c, _ := r.Get("52:54:00:00:00:01")
	if c.Hostname != "a31mredbcd[0m" {
		t.Fatalf("%q", c.Hostname)
	}
}

func TestEvictionKeepsBootingClients(t *testing.T) {
	r := New(2)
	r.Seen(Client{MAC: "52:54:00:00:00:01", VendorClass: "PXEClient:Arch:00007"})
	r.Seen(Client{MAC: "02:00:00:00:00:01"})
	r.Seen(Client{MAC: "02:00:00:00:00:02"})
	r.Seen(Client{MAC: "02:00:00:00:00:03"})
	if _, ok := r.Get("52:54:00:00:00:01"); !ok || r.Len() != 2 {
		t.Fatalf("booting client evicted: %+v", r.List())
	}

	// All booting: a client that is not does not get in; a booting one
	// replaces the oldest.
	r = New(2)
	r.Seen(Client{MAC: "52:54:00:00:00:01", UserClass: "iPXE"})
	r.Seen(Client{MAC: "52:54:00:00:00:02", VendorClass: "HTTPClient:Arch:00016"})
	r.Seen(Client{MAC: "02:00:00:00:00:09"})
	if _, ok := r.Get("02:00:00:00:00:09"); ok || r.Len() != 2 {
		t.Fatalf("non-booting client pushed out a booting one: %+v", r.List())
	}
	r.Seen(Client{MAC: "52:54:00:00:00:03", VendorClass: "PXEClient"})
	if _, ok := r.Get("52:54:00:00:00:01"); ok {
		t.Fatalf("oldest booting client kept: %+v", r.List())
	}
}
