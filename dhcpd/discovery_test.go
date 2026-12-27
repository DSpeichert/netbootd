package dhcpd

import (
	"net"
	"testing"

	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/store"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
)

func TestNoteUnknown(t *testing.T) {
	st, _ := store.NewStore(store.Config{})
	server := &Server{store: st, Discovered: discovery.New(0), Interface: net.Interface{Index: 7, Name: "br0"}}

	mac, _ := net.ParseMAC("52:54:00:00:00:aa")
	req, err := dhcpv4.NewDiscovery(mac, dhcpv4.WithOption(dhcpv4.OptHostName("node")),
		dhcpv4.WithOption(dhcpv4.OptClassIdentifier("PXEClient:Arch:00007")))
	if err != nil {
		t.Fatal(err)
	}
	server.noteUnknown(req, 7)
	c, ok := server.Discovered.Get("52:54:00:00:00:aa")
	if !ok || c.Hostname != "node" || c.Interface != "br0" || c.MessageType != "DISCOVER" || !c.PXE() {
		t.Fatalf("got %+v", c)
	}

	odd, _ := dhcpv4.NewDiscovery(mac)
	odd.ClientHWAddr = net.HardwareAddr{2}
	server.noteUnknown(odd, 7)
	ib, _ := dhcpv4.NewDiscovery(mac)
	ib.HWType = iana.HWTypeInfiniband
	server.noteUnknown(ib, 7)
	if n := server.Discovered.Len(); n != 1 {
		t.Fatalf("non-Ethernet clients kept: %v", server.Discovered.List())
	}
}
