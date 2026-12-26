package dhcpd

import (
	"net"
	"testing"

	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/store"
	"github.com/insomniacslk/dhcp/dhcpv4"
)

// badStore hands out a manifest the store would refuse: an IPv6 address in
// the ipv4 field, which the reply's 4-byte fields cannot hold.
type badStore struct {
	store.Store
	m *manifest.Manifest
}

func (b badStore) FindByMAC(net.HardwareAddr) *manifest.Manifest { return b.m }

func TestHandleMsg4RecoversPanic(t *testing.T) {
	st, _ := store.NewStore(store.Config{})
	ip, n, _ := net.ParseCIDR("fd00::5/64")
	n.IP = ip
	server := &Server{
		store:    badStore{st, &manifest.Manifest{ID: "v6", IPv4: manifest.IPWithNet{IP: ip, Net: *n}}},
		serverIP: net.IPv4(10, 0, 0, 1).To4(),
	}
	mac, _ := net.ParseMAC("52:54:00:00:00:aa")
	req, err := dhcpv4.NewDiscovery(mac)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBroadcast() // straight to building the reply, no ARP injection
	// Must return (dropping the packet), not panic.
	server.HandleMsg4(req.ToBytes(), nil, &net.UDPAddr{IP: net.IPv4zero, Port: 68})
}
