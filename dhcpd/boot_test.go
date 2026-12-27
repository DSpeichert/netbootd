package dhcpd

import (
	"net"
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
	if resp.BootFileNameOption() != "undionly.kpxe" || resp.ClassIdentifier() != "" {
		t.Errorf("PXE: %q %q", resp.BootFileNameOption(), resp.ClassIdentifier())
	}
}
