// Package dhcpd contains snippets from MIT-licensed coredhcp project at
// https://github.com/coredhcp/coredhcp
package dhcpd

import (
	"errors"
	"net"
	"net/url"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/DSpeichert/netbootd/dhcpd/arp"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	mfest "github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"golang.org/x/net/ipv4"
)

func (server *Server) HandleMsg4(buf []byte, oob *ipv4.ControlMessage, peer net.Addr) {
	// One bad packet, or a manifest the store should have refused, must not
	// take every service of the process down with it.
	defer func() {
		if r := recover(); r != nil {
			server.logger.Error().
				Interface("panic", r).
				Bytes("stack", debug.Stack()).
				Msg("DHCP handler panicked; packet dropped")
		}
	}()
	var (
		resp         *dhcpv4.DHCPv4
		err          error
		bootFileSize int
		manifest     *mfest.Manifest
	)

	req, err := dhcpv4.FromBytes(buf)
	if err != nil {
		server.logger.Error().Err(err).Msg("Error parsing DHCPv4 request")
		return
	}

	server.logger.Trace().
		Str("peer", peer.String()).
		Interface("request", req.Summary()).
		Msg("Received DHCP packet")

	if req.OpCode != dhcpv4.OpcodeBootRequest {
		server.logger.Error().
			Int("opcode", int(req.OpCode)).
			Msg("unsupported opcode")
		server.Metrics.DHCPIgnored("unsupported")
		return
	}

	resp, err = dhcpv4.NewReplyFromRequest(req)
	if err != nil {
		server.logger.Error().
			Err(err).
			Msg("failed to build reply")
		return
	}

	switch mt := req.MessageType(); mt {
	case dhcpv4.MessageTypeDiscover:
		resp.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeOffer))
	case dhcpv4.MessageTypeRequest:
		resp.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeAck))
	case dhcpv4.MessageTypeRelease:
		server.Metrics.DHCPIgnored("unsupported")
		return
	default:
		server.logger.Error().
			Str("type", mt.String()).
			Msg("unknown message type")
		server.Metrics.DHCPIgnored("unsupported")
		return
	}

	// find local IP
	ifIndex := server.Interface.Index
	if ifIndex == 0 && oob != nil {
		ifIndex = oob.IfIndex
	}
	// A relayed request: the address of ours the relay sent it to, if any.
	relayDst := relayedTo(req, oob)
	localIp := server.serverIP
	if localIp == nil {
		localIp = relayDst
	}
	if localIp == nil {
		localIp, err = getIpv4ForInterface(ifIndex)
	}
	if err != nil {
		server.logger.Error().
			Err(err).
			Int("ifIndex", ifIndex).
			Msg("failed to find local interface")
		server.Metrics.DHCPIgnored("no_interface")
		resp = nil
		goto response
	}

	manifest = store.Effective(server.store, server.store.FindByMAC(req.ClientHWAddr))
	if manifest == nil {
		server.logger.Info().
			Str("MAC", req.ClientHWAddr.String()).
			Msg("ignore packet from unknown MAC")
		server.noteUnknown(req, ifIndex)
		server.Metrics.DHCPIgnored("unknown_mac")
		resp = nil
		goto response
	}

	// server ID
	if req.ServerIPAddr != nil &&
		!req.ServerIPAddr.Equal(net.IPv4zero) &&
		!req.ServerIPAddr.Equal(localIp) {
		server.logger.Trace().
			Msg("requested server ID does not match this server's ID")
		server.Metrics.DHCPIgnored("other_server")
		resp = nil
		goto response
	} else {
		resp.ServerIPAddr = make(net.IP, net.IPv4len)
		copy(resp.ServerIPAddr[:], localIp)
		resp.UpdateOption(dhcpv4.OptServerIdentifier(localIp))
	}

	resp.YourIPAddr = manifest.IPv4.IP
	resp.Options.Update(dhcpv4.OptSubnetMask(manifest.IPv4.Net.Mask))

	// lease time
	if req.OpCode == dhcpv4.OpcodeBootRequest && manifest.LeaseDuration != 0 {
		resp.Options.Update(dhcpv4.OptIPAddressLeaseTime(manifest.LeaseDuration))
	}

	// hostname
	if req.IsOptionRequested(dhcpv4.OptionHostName) {
		resp.Options.Update(dhcpv4.OptHostName(manifest.Hostname))
	}

	// dns
	if req.IsOptionRequested(dhcpv4.OptionDomainNameServer) {
		resp.Options.Update(dhcpv4.OptDNS(manifest.DNS...))
	}

	// router
	if req.IsOptionRequested(dhcpv4.OptionRouter) {
		resp.Options.Update(dhcpv4.OptRouter(manifest.Router...))
	}

	// NTP
	if req.IsOptionRequested(dhcpv4.OptionNTPServers) {
		resp.Options.Update(dhcpv4.OptNTPServers(manifest.NTP...))
	}

	// NBP
	if req.IsOptionRequested(dhcpv4.OptionTFTPServerName) && !manifest.Suspended {
		resp.Options.Update(dhcpv4.OptTFTPServerName(localIp.String()))
	}

	server.setBootFile(req, resp, manifest, localIp)

	if req.IsOptionRequested(dhcpv4.OptionBootFileSize) && bootFileSize > 0 {
		resp.Options.Update(dhcpv4.Option{
			Code:  dhcpv4.OptionBootFileSize,
			Value: Uint8(bootFileSize),
		})
	}

	// iPXE specific
	if stringSlicesEqual(req.UserClass(), []string{"iPXE"}) {
		// netbootd is not a ProxyDHCP server: tell iPXE not to wait for one.
		// Without this, iPXE holds the offer for its ProxyDHCP timeout
		// (2s upstream, 11s in PXE-spec builds such as QEMU's) on every boot.
		resp.Options.Update(ipxeEncapsulatedOptions(ipxeNoPxeDhcp, 1))
	}

response:
	// continue main handler
	if resp != nil {
		src := peer
		var peer *net.UDPAddr
		if !req.GatewayIPAddr.IsUnspecified() {
			peer = relayPeer(req, src)
		} else if resp.MessageType() == dhcpv4.MessageTypeNak {
			peer = &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
		} else if !req.ClientIPAddr.IsUnspecified() {
			peer = &net.UDPAddr{IP: req.ClientIPAddr, Port: dhcpv4.ClientPort}
		} else if req.IsBroadcast() {
			peer = &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
		} else {
			// we must inject ARP to unicast to IP/MAC that's not on the network yet
			device := server.Interface.Name
			if device == "" && oob != nil && oob.IfIndex != 0 {
				if netif, err := net.InterfaceByIndex(oob.IfIndex); err == nil {
					device = netif.Name
				}
			}
			rawConn, err := server.UdpConn.SyscallConn()
			if device != "" && err == nil {
				rawConn.Control(func(fd uintptr) {
					err = arp.InjectArpFd(fd, resp.YourIPAddr, req.ClientHWAddr, arp.ATF_COM, device)
				})
				if err != nil && runtime.GOOS == "linux" {
					server.logger.Error().
						Err(err).
						Msg("ioctl failed")
				}
			}

			if device != "" && err == nil {
				peer = &net.UDPAddr{IP: resp.YourIPAddr, Port: dhcpv4.ClientPort}
			} else {
				// fall back to broadcast
				peer = &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
			}
		}

		var woob *ipv4.ControlMessage
		if peer.IP.Equal(net.IPv4bcast) || peer.IP.IsLinkLocalUnicast() {
			// Direct broadcasts and link-local to the interface the request was
			// received on. Other packets should use the normal routing table in
			// case of asymmetric routing.
			switch {
			case server.Interface.Index != 0:
				woob = &ipv4.ControlMessage{IfIndex: server.Interface.Index}
			case oob != nil && oob.IfIndex != 0:
				woob = &ipv4.ControlMessage{IfIndex: oob.IfIndex}
			default:
				server.logger.Error().
					Str("peer", peer.String()).
					Msg("did not receive interface information")
			}
		}
		if relayDst != nil {
			// Reply from the address the relay sent to: a relay on its own
			// port (RFC 8357) may only accept replies from there.
			if woob == nil {
				woob = &ipv4.ControlMessage{}
			}
			woob.Src = relayDst
		}

		server.logger.Debug().
			Interface("response", resp).
			Msg("sending DHCP packet")

		if _, err := server.WriteTo(resp.ToBytes(), woob, peer); err != nil {
			server.logger.Error().
				Err(err).
				Str("peer", peer.String()).
				Msg("conn.Write failed")
			server.Metrics.DHCPIgnored("send_failed")
		} else if manifest != nil {
			server.Events.Add(dhcpEvent(manifest.ID, req, resp))
			// Firmware getting a boot file starts a network boot, and so does
			// iPXE unless it was just chainloaded (see metrics.IPXEBoot);
			// renewals and replies without a boot file do not.
			boot := bootKind(req, resp)
			server.Metrics.DHCPReply(manifest.ID, resp.MessageType().String(), boot)
		}

	} else {
		server.logger.Trace().
			Msg("dropping request because response is nil")
	}
}

// dhcpEvent describes a reply that was sent, e.g. "OFFER 10.0.0.5 boot.ipxe".
func dhcpEvent(manifestID string, req, resp *dhcpv4.DHCPv4) events.Event {
	fields := map[string]string{
		"messageType": resp.MessageType().String(),
		"ip":          resp.YourIPAddr.String(),
		"mac":         req.ClientHWAddr.String(),
	}
	msg := resp.MessageType().String() + " " + resp.YourIPAddr.String()
	if bootFile := replyBootFile(resp); bootFile != "" {
		fields["bootFile"] = bootFile
		msg += " " + bootFile
	}
	if uc := req.UserClass(); len(uc) > 0 {
		fields["userClass"] = strings.Join(uc, ",")
	}
	if vc := req.ClassIdentifier(); vc != "" {
		fields["vendorClass"] = vc
	}
	return events.Event{Manifest: manifestID, Type: events.TypeDHCP, Message: msg, Fields: fields}
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i, v := range a {
		if v != b[i] {
			return false
		}
	}
	return true
}

func getIpv4ForInterface(i int) (net.IP, error) {
	netif, err := net.InterfaceByIndex(i)
	if err != nil {
		return nil, err
	}
	addresses, err := netif.Addrs()
	if err != nil {
		return nil, err
	}
	for _, address := range addresses {
		if ipnet, ok := address.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.To4(), nil
			}
		}
	}
	return nil, errors.New("no IP found")
}

// noteUnknown remembers a client whose MAC no manifest has. Only Ethernet
// MACs are kept: the API names clients by MAC and accepts only 6-byte ones.
func (server *Server) noteUnknown(req *dhcpv4.DHCPv4, ifIndex int) {
	if server.Discovered == nil || req.HWType != iana.HWTypeEthernet || len(req.ClientHWAddr) != 6 {
		return
	}
	// A manifest stored between the lookup above and this (an attach racing
	// the packet) can leave the client listed; GET /api/discovered drops
	// clients that have a manifest, so that costs no second lookup here.
	server.Discovered.Seen(discovered(req, server.interfaceName(ifIndex)))
}

// interfaceName returns the name of the interface with this index, cached:
// looking it up costs a netlink dump, too much to do for every packet.
func (server *Server) interfaceName(ifIndex int) string {
	if ifIndex <= 0 {
		return ""
	}
	if ifIndex == server.Interface.Index {
		return server.Interface.Name
	}
	if name, ok := server.ifNames.Load(ifIndex); ok {
		return name.(string)
	}
	ifi, err := net.InterfaceByIndex(ifIndex)
	if err != nil {
		return ""
	}
	server.ifNames.Store(ifIndex, ifi.Name)
	return ifi.Name
}

// discovered describes a request from a MAC that no manifest has.
func discovered(req *dhcpv4.DHCPv4, ifName string) discovery.Client {
	c := discovery.Client{
		MAC:         req.ClientHWAddr.String(),
		MessageType: req.MessageType().String(),
		Hostname:    req.HostName(),
		VendorClass: req.ClassIdentifier(),
	}
	if uc := req.UserClass(); len(uc) > 0 {
		c.UserClass = uc[0]
	}
	if arch := req.ClientArch(); len(arch) > 0 {
		c.Arch = arch[0].String()
	}
	if req.GatewayIPAddr != nil && !req.GatewayIPAddr.IsUnspecified() {
		c.Relay = req.GatewayIPAddr.String()
	}
	c.Interface = ifName
	return c
}

// httpClientClass is the vendor class (option 60) of UEFI HTTP boot
// clients, which a server must send back (UEFI specification, HTTP Boot).
const httpClientClass = "HTTPClient"

// isHTTPBootClient reports whether the client is UEFI firmware asking for
// HTTP boot (not iPXE, which goes by its user class).
func isHTTPBootClient(req *dhcpv4.DHCPv4) bool {
	return strings.HasPrefix(req.ClassIdentifier(), httpClientClass)
}

// bootFile names the file a client should boot: the manifest's boot file
// for iPXE (or when the manifest does not use iPXE), else the bundled iPXE
// build for the client's architecture.
func bootFile(req *dhcpv4.DHCPv4, manifest *mfest.Manifest) string {
	if stringSlicesEqual(req.UserClass(), []string{"iPXE"}) || !manifest.Ipxe {
		return manifest.BootFilename
	}
	var arch iana.Arch = iana.INTEL_X86PC
	if isHTTPBootClient(req) {
		arch = iana.EFI_X86_64_HTTP // HTTP boot is UEFI: never the BIOS build
	}
	if a := req.ClientArch(); len(a) > 0 {
		arch = a[0]
	}
	switch arch {
	case iana.INTEL_X86PC:
		return "undionly.kpxe"
	case iana.EFI_ARM64, iana.EFI_ARM64_HTTP:
		return "ipxe_arm64.efi"
	default: // x86-64 UEFI, over PXE or HTTP; other architectures have no bundled build
		return "ipxe.efi"
	}
}

// bootURL is the HTTP URL of a boot file on this server, for HTTP boot. A
// boot file that is already an http(s) URL is used as it is. It reports
// false for no boot file, or a URL with another scheme (such as tftp://),
// which HTTP boot cannot fetch. Anything without "://" is a path, even with
// a colon in it (grub:x.efi).
func (server *Server) bootURL(localIP net.IP, file string) (string, bool) {
	if file == "" {
		return "", false
	}
	if strings.Contains(file, "://") {
		if u, err := url.Parse(file); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return file, true
		}
		return "", false
	}
	port := server.HTTPPort
	if port == 0 {
		port = 80
	}
	host := localIP.String()
	if port != 80 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return (&url.URL{Scheme: "http", Host: host, Path: "/" + strings.TrimPrefix(file, "/")}).String(), true
}

// setBootFile puts the boot file for the client into resp, unless the
// manifest is suspended: in option 67 if the client asked for it, and in the
// BOOTP header's file field, as ISC dhcpd does, for clients that read it from
// there and need not ask for option 67 (U-Boot, some PXE ROMs). The header is
// filled for boot clients and for manifests without iPXE, not for an
// installed OS's DHCP client, which would get the bundled iPXE's name.
//
// UEFI HTTP boot clients say so in their vendor class and must get it back,
// with a URL as the boot file; they may not ask for option 67.
//
// netbootd sends no option 60 (PXEClient) and 43 to PXE ROMs: those make an
// offer a PXE one, which OVMF's PXE client handles no faster, and after which
// some ROMs look for a boot server.
func (server *Server) setBootFile(req, resp *dhcpv4.DHCPv4, manifest *mfest.Manifest, localIp net.IP) {
	if manifest.Suspended {
		return
	}
	asked := req.IsOptionRequested(dhcpv4.OptionBootfileName)
	header := asked || isBootClient(req) || !manifest.Ipxe
	if !asked && !header {
		return
	}
	file := bootFile(req, manifest)
	if isHTTPBootClient(req) {
		// No URL (and no HTTPClient class, which would make it an HTTP boot
		// offer) without a boot file that HTTP can serve.
		u, ok := server.bootURL(localIp, file)
		if !ok {
			server.logger.Warn().Str("manifest", manifest.ID).Str("bootFilename", file).
				Msg("UEFI HTTP boot client, but no boot file to give it a URL for")
			return
		}
		file = u
		asked = true // it must get option 67
		resp.Options.Update(dhcpv4.OptClassIdentifier(httpClientClass))
	}
	if asked {
		resp.Options.Update(dhcpv4.OptBootFileName(file))
	}
	if header && len(file) < 128 { // 128 bytes, NUL terminated
		resp.BootFileName = file
	}
}

// isBootClient reports whether the client is network boot firmware or iPXE:
// a PXE or HTTP boot vendor class, or the iPXE user class.
func isBootClient(req *dhcpv4.DHCPv4) bool {
	vc := req.ClassIdentifier()
	return strings.HasPrefix(vc, "PXEClient") || strings.HasPrefix(vc, httpClientClass) ||
		stringSlicesEqual(req.UserClass(), []string{"iPXE"})
}

// replyBootFile is the boot file a reply gives: option 67, else the header's.
func replyBootFile(resp *dhcpv4.DHCPv4) string {
	if f := resp.BootFileNameOption(); f != "" {
		return f
	}
	return resp.BootFileName
}

// bootKind tells what a reply means for the boot clock (see metrics.Boot):
// a boot file for iPXE, or for boot firmware (PXE, UEFI HTTP boot, U-Boot by
// vendor class); not for any other client, such as an installed OS.
func bootKind(req, resp *dhcpv4.DHCPv4) metrics.Boot {
	if replyBootFile(resp) == "" {
		return metrics.NoBoot
	}
	vc := req.ClassIdentifier()
	switch {
	case stringSlicesEqual(req.UserClass(), []string{"iPXE"}):
		return metrics.IPXEBoot
	case strings.HasPrefix(vc, "PXEClient") || strings.HasPrefix(vc, httpClientClass) || strings.HasPrefix(vc, "U-Boot"):
		return metrics.FirmwareBoot
	}
	return metrics.NoBoot
}

// relayPeer is where a reply to a request relayed through giaddr goes: the
// relay's server port (67), or, if the relay included the Relay Source Port
// sub-option of option 82 (RFC 8357), the UDP port it sent the request from.
// The reply carries option 82 back (NewReplyFromRequest copies it), as RFC
// 3046 requires.
func relayPeer(req *dhcpv4.DHCPv4, src net.Addr) *net.UDPAddr {
	peer := &net.UDPAddr{IP: req.GatewayIPAddr, Port: dhcpv4.ServerPort}
	if rai := req.RelayAgentInfo(); rai != nil && rai.Has(dhcpv4.RelaySourcePortSubOption) {
		if u, ok := src.(*net.UDPAddr); ok && u.Port > 0 {
			peer.Port = u.Port
		}
	}
	return peer
}

// relayedTo is the address a relay sent the request to, if that is one of
// this host's addresses (on any interface, such as a service address on a
// loopback or dummy interface; not 127/8), else nil, as it is for a request
// that was not relayed. Without --address, netbootd answers relayed clients
// as that address (server identifier, next server, HTTP boot URL), not as the
// first address of the interface the request came in on; and it replies from
// it. A relay sending to a (subnet) broadcast address, which no interface
// has, gets the interface's first address.
func relayedTo(req *dhcpv4.DHCPv4, oob *ipv4.ControlMessage) net.IP {
	if req.GatewayIPAddr.IsUnspecified() || oob == nil {
		return nil
	}
	dst := oob.Dst.To4()
	if dst == nil || dst.IsLoopback() {
		return nil
	}
	addrs, err := hostAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if a.Equal(dst) {
			return dst
		}
	}
	return nil
}

// hostAddrs lists this host's IP addresses; a variable for tests.
var hostAddrs = func() ([]net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			ips = append(ips, n.IP)
		}
	}
	return ips, nil
}
