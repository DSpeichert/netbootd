package manifest

import (
	"net"
	"testing"
)

func TestWithProfileLeavesManifestAlone(t *testing.T) {
	m := Manifest{ID: "m", Mounts: []Mount{{Path: "/a"}}, Vars: map[string]interface{}{"k": "m"}}
	p := &Profile{ID: "p", Ipxe: true, Mounts: []Mount{{Path: "/a/"}, {Path: "/a", PathIsPrefix: true}, {Path: "/b"}},
		Vars: map[string]interface{}{"k": "p", "j": "p"}}
	e := m.WithProfile(p)
	if len(m.Mounts) != 1 || len(m.Vars) != 1 || m.Ipxe {
		t.Fatalf("manifest changed: %+v", m)
	}
	// "/a/" is the same path as "/a"; the prefix mount of /a is a different mount.
	if len(e.Mounts) != 3 || e.Mounts[1].Path != "/a" || !e.Mounts[1].PathIsPrefix || e.Mounts[2].Path != "/b" {
		t.Fatalf("mounts: %+v", e.Mounts)
	}
	if e.Vars["k"] != "m" || e.Vars["j"] != "p" || !e.Ipxe || e.ID != "m" {
		t.Fatalf("got %+v", e)
	}
	if got := m.WithProfile(nil); got.ID != "m" || got.Ipxe {
		t.Fatalf("nil profile: %+v", got)
	}
}

func TestPoolAddresses(t *testing.T) {
	_, n, _ := net.ParseCIDR("10.0.0.0/8")
	p := Pool{Start: IPWithNet{IP: net.ParseIP("10.0.0.254"), Net: *n}, End: net.ParseIP("10.0.1.1")}
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	var got []string
	p.Addresses(func(ip net.IP) bool { got = append(got, ip.String()); return true })
	if want := []string{"10.0.0.254", "10.0.0.255", "10.0.1.0", "10.0.1.1"}; len(got) != 4 || got[0] != want[0] || got[3] != want[3] || got[2] != want[2] {
		t.Fatalf("got %v", got)
	}
	if !p.Contains(net.ParseIP("10.0.1.0")) || p.Contains(net.ParseIP("10.0.1.2")) || p.Contains(net.ParseIP("::1")) {
		t.Fatal("Contains")
	}
	if a := p.Address(net.ParseIP("10.0.1.0")); a.String() != "10.0.1.0/8" || a.Net.IP.String() != "10.0.0.0" {
		t.Fatalf("Address: %v %v", a, a.Net.IP)
	}

	_, all, _ := net.ParseCIDR("255.255.255.0/24")
	top := Pool{Start: IPWithNet{IP: net.ParseIP("255.255.255.254"), Net: *all}, End: net.ParseIP("255.255.255.255")}
	n2 := 0
	top.Addresses(func(net.IP) bool { n2++; return true })
	if n2 != 2 {
		t.Fatalf("pool at the top of the address space: %d addresses", n2)
	}
}

func TestProfileYamlJsonRoundTrip(t *testing.T) {
	p, err := ProfileFromYaml([]byte("id: p\npool: {start: 10.0.0.10/24, end: 10.0.0.20}\nleaseDuration: 1h\n"), "/srv")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := p.ToJson()
	q, err := ProfileFromJson(b, "/srv")
	if err != nil || q.Pool == nil || q.Pool.Start.String() != "10.0.0.10/24" || q.Pool.End.String() != "10.0.0.20" || q.LeaseDuration != p.LeaseDuration {
		t.Fatalf("got %+v %v from %s", q, err, b)
	}
}

func TestPoolSmallNetworks(t *testing.T) {
	for _, c := range []struct {
		yaml string
		ok   bool
	}{
		{"id: p\npool: {start: 10.0.0.0/31, end: 10.0.0.1}\n", true},
		{"id: p\npool: {start: 10.0.0.5/32, end: 10.0.0.5}\n", true},
		{"id: p\npool: {start: 10.0.0.1/30, end: 10.0.0.2}\n", true},
		{"id: p\npool: {start: 10.0.0.1/30, end: 10.0.0.3}\n", false},
		{"id: p\nunknownKey: 1\n", false},
	} {
		if _, err := ProfileFromYaml([]byte(c.yaml), "/srv"); (err == nil) != c.ok {
			t.Errorf("%q: err %v", c.yaml, err)
		}
	}
}

func TestCheckHost(t *testing.T) {
	for s, ok := range map[string]bool{
		"10.0.0.5/24": true, "10.0.0.0/31": true, "10.0.0.7/32": true,
		"10.0.0.0/24": false, "10.0.0.255/24": false, "10.0.0.6/0": false, "0.0.0.0/8": false,
		"255.255.255.255/8": false, "224.0.0.1/4": false, "127.0.0.1/8": false, "2001:db8::1/64": false,
	} {
		var n IPWithNet
		if err := n.UnmarshalText([]byte(s)); err != nil {
			t.Fatal(err)
		}
		if err := n.CheckHost(); (err == nil) != ok {
			t.Errorf("%s: %v", s, err)
		}
	}
}
