// Package dhcpd contains snippets from MIT-licensed coredhcp project at
// https://github.com/coredhcp/coredhcp
package dhcpd

import (
	"fmt"
	"net"
	"sync"

	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/ipv4"
)

type Server struct {
	UdpConn *net.UDPConn
	*ipv4.PacketConn
	net.Interface
	address *net.UDPAddr
	// serverIP, if set, is used as the DHCP server identifier and next-server
	// instead of the first IPv4 address of the receiving interface.
	serverIP net.IP
	logger   zerolog.Logger
	store    store.Store
	// Events, if set, records every reply sent to a known machine.
	Events *events.Journal
	// Metrics, if set, counts what the server does.
	Metrics *metrics.Metrics
	// HTTPPort is the port of netbootd's HTTP server, for the boot file URLs
	// given to UEFI HTTP boot clients (0: 80).
	HTTPPort int
	// Discovered, if set, remembers clients whose MAC no manifest has.
	Discovered *discovery.Registry

	ifNames sync.Map // interface index → name, see interfaceName
}

func NewServer(addr, ifname string, store store.Store) (server *Server, err error) {
	var ip net.IP
	// only parse addr if non-zero length
	if addr != "" {
		ip = net.ParseIP(addr).To4()
		if ip == nil {
			return nil, fmt.Errorf("invalid IPv4 address: %s", addr)
		}
		// DHCP clients without an address broadcast to 255.255.255.255, which a
		// socket bound to a unicast address never receives. Instead of binding
		// to the address, bind to the interface that owns it.
		if ifname == "" {
			ifname, err = interfaceForIP(ip)
			if err != nil {
				return nil, err
			}
		}
	}
	server = &Server{
		address: &net.UDPAddr{
			Port: 67,
			Zone: ifname,
		},
		serverIP: ip,
		logger:   log.With().Str("service", "dhcpv4").Logger(),
		store:    store,
	}

	return server, nil
}

// interfaceForIP returns the name of the interface that has ip assigned.
func interfaceForIP(ip net.IP) (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.Equal(ip) {
				return iface.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no interface has address %s", ip)
}

// MaxDatagram is the maximum length of message that can be received.
const MaxDatagram = 1 << 16

func (server *Server) Serve() {
	var err error

	// binds to specific interface (e.g. eth0) if provided
	server.UdpConn, err = server4.NewIPv4UDPConn(server.address.Zone, server.address)
	if err != nil {
		server.logger.Fatal().
			Err(err).
			Msgf("Cannot bind to %+v", server.address)
		return
	}
	server.PacketConn = ipv4.NewPacketConn(server.UdpConn)
	var ifi *net.Interface
	if server.address.Zone != "" {
		ifi, err = net.InterfaceByName(server.address.Zone)
		if err != nil {
			server.logger.Fatal().
				Err(err).
				Msg("could not find interface: " + server.address.Zone)
			return
		}
		server.Interface = *ifi
	} else {
		// When not bound to an interface, we need the information in each
		// packet to know which interface it came on
		err = server.SetControlMessage(ipv4.FlagInterface, true)
		if err != nil {
			server.logger.Fatal().
				Err(err).
				Msg("Cannot set control message when not specifying interface")
			return
		}
	}
	// The destination address of each packet: for a relayed request, the
	// address the relay sent it to, which is the one its clients reach.
	if err := server.SetControlMessage(ipv4.FlagDst, true); err != nil {
		server.logger.Warn().Err(err).Msg("cannot get the destination address of DHCP packets")
	}

	if server.address.IP.IsMulticast() {
		err = server.JoinGroup(ifi, server.address)
		if err != nil {
			server.logger.Fatal().
				Err(err).
				Msg("Cannot join multicast group")
			return
		}
	}

	log.Debug().Msgf("Listen %s", server.LocalAddr())
	for {
		b := make([]byte, MaxDatagram)

		n, oob, peer, err := server.ReadFrom(b)
		if err != nil {
			server.logger.
				Error().
				Err(err).
				Msg("error reading from connection")
			continue
		}
		go server.HandleMsg4(b[:n], oob, peer.(*net.UDPAddr))
	}
}
