package dhcpd

import (
	"github.com/DSpeichert/netbootd/metrics"
	"golang.org/x/net/ipv4"
	"net"
	"strings"
	"testing"

	mfest "github.com/DSpeichert/netbootd/manifest"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
)

func request(t *testing.T, vendor, userClass string, arch *iana.Arch) *dhcpv4.DHCPv4 {
	t.Helper()
	mac, _ := net.ParseMAC("52:54:00:00:00:01")
	mods := []dhcpv4.Modifier{}
	if vendor != "" {
		mods = append(mods, dhcpv4.WithOption(dhcpv4.OptClassIdentifier(vendor)))
	}
	if userClass != "" {
		mods = append(mods, dhcpv4.WithOption(dhcpv4.OptUserClass(userClass)))
	}
	if arch != nil {
		mods = append(mods, dhcpv4.WithOption(dhcpv4.OptClientArch(*arch)))
	}
	req, err := dhcpv4.NewDiscovery(mac, mods...)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func archp(a iana.Arch) *iana.Arch { return &a }

func TestBootFile(t *testing.T) {
	ipxe := &mfest.Manifest{Ipxe: true, BootFilename: "boot.ipxe"}
	plain := &mfest.Manifest{BootFilename: "pxelinux.0"}
	for _, c := range []struct {
		name     string
		req      *dhcpv4.DHCPv4
		manifest *mfest.Manifest
		want     string
	}{
		{"BIOS PXE", request(t, "PXEClient:Arch:00000:UNDI:002001", "", archp(iana.INTEL_X86PC)), ipxe, "undionly.kpxe"},
		{"no arch option", request(t, "PXEClient", "", nil), ipxe, "undionly.kpxe"},
		{"x64 UEFI PXE", request(t, "PXEClient:Arch:00007:UNDI:003016", "", archp(iana.EFI_X86_64)), ipxe, "ipxe.efi"},
		{"x64 UEFI HTTP", request(t, "HTTPClient:Arch:00016:UNDI:003016", "", archp(iana.EFI_X86_64_HTTP)), ipxe, "ipxe.efi"},
		{"arm64 UEFI PXE", request(t, "PXEClient:Arch:00011:UNDI:003000", "", archp(iana.EFI_ARM64)), ipxe, "ipxe_arm64.efi"},
		{"arm64 UEFI HTTP", request(t, "HTTPClient:Arch:00019:UNDI:003000", "", archp(iana.EFI_ARM64_HTTP)), ipxe, "ipxe_arm64.efi"},
		{"iPXE itself", request(t, "PXEClient:Arch:00007", "iPXE", archp(iana.EFI_X86_64)), ipxe, "boot.ipxe"},
		{"manifest without iPXE", request(t, "PXEClient:Arch:00007", "", archp(iana.EFI_X86_64)), plain, "pxelinux.0"},
	} {
		if got := bootFile(c.req, c.manifest); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestBootURL(t *testing.T) {
	s := &Server{HTTPPort: 8080}
	ip := net.ParseIP("10.0.0.1")
	for file, want := range map[string]string{
		"ipxe.efi":                     "http://10.0.0.1:8080/ipxe.efi",
		"/images/boot me.efi":          "http://10.0.0.1:8080/images/boot%20me.efi",
		"https://example.net/boot.efi": "https://example.net/boot.efi",
		"":                             "",
		"tftp://10.0.0.9/x.efi":        "",
		"http:/x":                      "http://10.0.0.1:8080/http:/x",
		"grub:x.efi":                   "http://10.0.0.1:8080/grub:x.efi",
		"ftp://h/x":                    "",
	} {
		got, ok := s.bootURL(ip, file)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v, want %q", file, got, ok, want)
		}
	}
	if got, _ := (&Server{}).bootURL(ip, "a"); got != "http://10.0.0.1/a" {
		t.Errorf("default port: %q", got)
	}
	if !isHTTPBootClient(request(t, "HTTPClient:Arch:00016:UNDI:003016", "", nil)) || isHTTPBootClient(request(t, "PXEClient", "", nil)) {
		t.Error("isHTTPBootClient")
	}
	ipxe := &mfest.Manifest{Ipxe: true}
	if got := bootFile(request(t, "HTTPClient", "", nil), ipxe); got != "ipxe.efi" {
		t.Errorf("HTTP boot without option 93: %q", got)
	}
}

func TestSetBootFile(t *testing.T) {
	s := &Server{HTTPPort: 8080}
	ip := net.ParseIP("10.0.0.1")
	httpReq := func() *dhcpv4.DHCPv4 {
		return request(t, "HTTPClient:Arch:00016:UNDI:003016", "", archp(iana.EFI_X86_64_HTTP))
	}
	for _, c := range []struct {
		name          string
		req           *dhcpv4.DHCPv4
		manifest      *mfest.Manifest
		file, vendor  string
		hasBootOption bool
	}{
		{"HTTP boot, iPXE", httpReq(), &mfest.Manifest{Ipxe: true}, "http://10.0.0.1:8080/ipxe.efi", "HTTPClient", true},
		{"HTTP boot, URL", httpReq(), &mfest.Manifest{BootFilename: "https://x.example/b.efi"}, "https://x.example/b.efi", "HTTPClient", true},
		{"HTTP boot, no boot file", httpReq(), &mfest.Manifest{}, "", "", false},
		{"HTTP boot, tftp URL", httpReq(), &mfest.Manifest{BootFilename: "tftp://10.0.0.9/b.efi"}, "", "", false},
		{"HTTP boot, suspended", httpReq(), &mfest.Manifest{Ipxe: true, Suspended: true}, "", "", false},
		{"PXE did not ask", request(t, "PXEClient", "", nil), &mfest.Manifest{Ipxe: true}, "", "", false},
	} {
		resp, _ := dhcpv4.NewReplyFromRequest(c.req)
		s.setBootFile(c.req, resp, c.manifest, ip)
		if resp.Options.Has(dhcpv4.OptionBootfileName) != c.hasBootOption || resp.BootFileNameOption() != c.file || resp.ClassIdentifier() != c.vendor {
			t.Errorf("%s: file %q (option: %v), vendor class %q", c.name, resp.BootFileNameOption(), resp.Options.Has(dhcpv4.OptionBootfileName), resp.ClassIdentifier())
		}
	}
	pxe := request(t, "PXEClient:Arch:00000", "", archp(iana.INTEL_X86PC))
	pxe.UpdateOption(dhcpv4.OptParameterRequestList(dhcpv4.OptionBootfileName))
	resp, _ := dhcpv4.NewReplyFromRequest(pxe)
	s.setBootFile(pxe, resp, &mfest.Manifest{Ipxe: true}, ip)
	if resp.BootFileNameOption() != "undionly.kpxe" || resp.BootFileName != "undionly.kpxe" || resp.ClassIdentifier() != "" ||
		resp.Options.Has(dhcpv4.OptionVendorSpecificInformation) {
		t.Errorf("PXE ROM: option 67 %q, file %q, vendor class %q", resp.BootFileNameOption(), resp.BootFileName, resp.ClassIdentifier())
	}
	long := strings.Repeat("a", 128)
	resp, _ = dhcpv4.NewReplyFromRequest(pxe)
	s.setBootFile(pxe, resp, &mfest.Manifest{BootFilename: long}, ip)
	if resp.BootFileNameOption() != long || resp.BootFileName != "" {
		t.Errorf("long boot file: file field %q", resp.BootFileName)
	}

	// No client gets PXE vendor options: iPXE (also vendor class PXEClient),
	// a PXE ROM with nothing to boot, a client that is not PXE.
	for name, c := range map[string]struct {
		req      *dhcpv4.DHCPv4
		manifest *mfest.Manifest
	}{
		"iPXE":         {request(t, "PXEClient:Arch:00000", "iPXE", archp(iana.INTEL_X86PC)), &mfest.Manifest{Ipxe: true, BootFilename: "boot.ipxe"}},
		"no boot file": {request(t, "PXEClient:Arch:00000", "", archp(iana.INTEL_X86PC)), &mfest.Manifest{}},
		"not PXE":      {request(t, "", "", nil), &mfest.Manifest{BootFilename: "x"}},
	} {
		c.req.UpdateOption(dhcpv4.OptParameterRequestList(dhcpv4.OptionBootfileName))
		resp, _ := dhcpv4.NewReplyFromRequest(c.req)
		s.setBootFile(c.req, resp, c.manifest, ip)
		if resp.ClassIdentifier() != "" || resp.Options.Has(dhcpv4.OptionVendorSpecificInformation) {
			t.Errorf("%s: vendor class %q, option 43 %v", name, resp.ClassIdentifier(), resp.Options.Get(dhcpv4.OptionVendorSpecificInformation))
		}
	}
}

func TestBootFileHeader(t *testing.T) {
	s := &Server{HTTPPort: 8080}
	ip := net.ParseIP("10.0.0.1")
	for _, c := range []struct {
		name           string
		req            *dhcpv4.DHCPv4
		manifest       *mfest.Manifest
		header, option string
	}{
		// U-Boot reads the header and does not ask for option 67.
		{"U-Boot, no iPXE", request(t, "U-Boot.armv8", "", nil), &mfest.Manifest{BootFilename: "boot.scr"}, "boot.scr", ""},
		{"PXE ROM that did not ask", request(t, "PXEClient:Arch:00000", "", archp(iana.INTEL_X86PC)), &mfest.Manifest{Ipxe: true}, "undionly.kpxe", ""},
		{"installed OS, iPXE manifest", request(t, "udhcp 1.36.1", "", nil), &mfest.Manifest{Ipxe: true, BootFilename: "boot.ipxe"}, "", ""},
		{"suspended", request(t, "U-Boot.armv8", "", nil), &mfest.Manifest{BootFilename: "boot.scr", Suspended: true}, "", ""},
	} {
		resp, _ := dhcpv4.NewReplyFromRequest(c.req)
		s.setBootFile(c.req, resp, c.manifest, ip)
		if resp.BootFileName != c.header || resp.BootFileNameOption() != c.option {
			t.Errorf("%s: header %q, option 67 %q", c.name, resp.BootFileName, resp.BootFileNameOption())
		}
		if got := replyBootFile(resp); got != c.header {
			t.Errorf("%s: replyBootFile %q", c.name, got)
		}
	}
}

func TestUBootCountedAsBoot(t *testing.T) {
	s := &Server{HTTPPort: 8080}
	req := request(t, "U-Boot.armv8", "", nil)
	resp, _ := dhcpv4.NewReplyFromRequest(req)
	s.setBootFile(req, resp, &mfest.Manifest{BootFilename: "boot.scr"}, net.ParseIP("10.0.0.1"))
	if got := bootKind(req, resp); got != metrics.FirmwareBoot {
		t.Errorf("U-Boot: %v", got)
	}
	os := request(t, "udhcp 1.36.1", "", nil)
	resp, _ = dhcpv4.NewReplyFromRequest(os)
	s.setBootFile(os, resp, &mfest.Manifest{BootFilename: "boot.scr"}, net.ParseIP("10.0.0.1"))
	if got := bootKind(os, resp); got != metrics.NoBoot {
		t.Errorf("installed OS on an ipxe: false manifest: %v", got)
	}
}

func TestRelayPeer(t *testing.T) {
	relay := net.ParseIP("10.1.0.1")
	src := &net.UDPAddr{IP: relay, Port: 6767}
	plain := request(t, "PXEClient", "", nil)
	plain.GatewayIPAddr = relay
	if p := relayPeer(plain, src); !p.IP.Equal(relay) || p.Port != 67 {
		t.Errorf("relay without source port sub-option: %v", p)
	}
	withPort := request(t, "PXEClient", "", nil)
	withPort.GatewayIPAddr = relay
	withPort.UpdateOption(dhcpv4.OptRelayAgentInfo(
		dhcpv4.OptGeneric(dhcpv4.AgentCircuitIDSubOption, []byte("eth9")),
		dhcpv4.OptGeneric(dhcpv4.RelaySourcePortSubOption, nil)))
	if p := relayPeer(withPort, src); !p.IP.Equal(relay) || p.Port != 6767 {
		t.Errorf("RFC 8357 relay: %v", p)
	}
	resp, _ := dhcpv4.NewReplyFromRequest(withPort)
	if rai := resp.RelayAgentInfo(); rai == nil || string(rai.Get(dhcpv4.AgentCircuitIDSubOption)) != "eth9" {
		t.Errorf("option 82 not echoed: %v", resp.Options)
	}
}

func TestRelayedTo(t *testing.T) {
	relayed := request(t, "PXEClient", "", nil)
	relayed.GatewayIPAddr = net.ParseIP("10.1.0.1")
	local := request(t, "PXEClient", "", nil)
	at := func(ip string) *ipv4.ControlMessage { return &ipv4.ControlMessage{Dst: net.ParseIP(ip), IfIndex: 2} }
	saved := hostAddrs
	defer func() { hostAddrs = saved }()
	hostAddrs = func() ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("10.0.0.1"), net.ParseIP("10.0.0.2"),
			net.ParseIP("10.9.0.1"), net.ParseIP("fe80::1")}, nil
	}
	for _, c := range []struct {
		name string
		req  *dhcpv4.DHCPv4
		oob  *ipv4.ControlMessage
		want string
	}{
		{"relayed to netbootd", relayed, at("10.0.0.2"), "10.0.0.2"},
		{"relayed, broadcast", relayed, at("255.255.255.255"), ""},
		{"relayed, subnet broadcast", relayed, at("10.0.0.255"), ""},
		{"relayed to another interface's address", relayed, at("10.9.0.1"), "10.9.0.1"},
		{"relayed to loopback", relayed, at("127.0.0.1"), ""},
		{"relayed to an address not ours", relayed, at("10.7.0.1"), ""},
		{"relayed, no destination", relayed, &ipv4.ControlMessage{IfIndex: 2}, ""},
		{"relayed, no control message", relayed, nil, ""},
		{"not relayed", local, at("10.0.0.2"), ""},
	} {
		got := relayedTo(c.req, c.oob)
		if (c.want == "" && got != nil) || (c.want != "" && !got.Equal(net.ParseIP(c.want))) {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
