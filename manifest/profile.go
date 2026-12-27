package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"time"

	"gopkg.in/yaml.v2"
)

// Profile holds settings shared by many manifests: a manifest that names it
// (Manifest.Profile) inherits whatever it leaves unset, see WithProfile. A
// profile can also hand out addresses to machines attached to it (Pool).
type Profile struct {
	ID          string `yaml:"id"`
	Description string `yaml:"description"`

	// Pool, if set, is where addresses for newly attached machines come from.
	Pool *Pool `yaml:"pool"`

	Domain        string        `yaml:"domain"`
	LeaseDuration time.Duration `yaml:"leaseDuration"`
	DNS           []net.IP
	Router        []net.IP
	NTP           []net.IP
	Ipxe          bool
	BootFilename  string `yaml:"bootFilename"`
	Mounts        []Mount
	Vars          map[string]interface{}
}

// Pool is an inclusive range of IPv4 addresses, Start to End, in Start's
// network (its prefix length is the one given to manifests made from it).
type Pool struct {
	Start IPWithNet `yaml:"start"`
	End   net.IP    `yaml:"end"`
}

// Contains reports whether ip is in the pool.
func (p Pool) Contains(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && bytes.Compare(ip4, p.Start.IP.To4()) >= 0 && bytes.Compare(ip4, p.End.To4()) <= 0
}

// Addresses calls yield for each address of the pool in order, until it
// returns false.
func (p Pool) Addresses(yield func(net.IP) bool) {
	ip := append(net.IP(nil), p.Start.IP.To4()...)
	end := p.End.To4()
	for bytes.Compare(ip, end) <= 0 {
		if !yield(append(net.IP(nil), ip...)) {
			return
		}
		for i := len(ip) - 1; i >= 0; i-- { // ip++
			ip[i]++
			if ip[i] != 0 {
				break
			}
			if i == 0 { // wrapped past 255.255.255.255
				return
			}
		}
	}
}

// Address returns ip with the pool's network, as a manifest's IPv4 value.
func (p Pool) Address(ip net.IP) IPWithNet {
	return IPWithNet{IP: ip.To4(), Net: net.IPNet{IP: ip.To4().Mask(p.Start.Net.Mask), Mask: p.Start.Net.Mask}}
}

func (p Pool) validate() error {
	start, end := p.Start.IP.To4(), p.End.To4()
	if start == nil || end == nil {
		return errors.New("pool start and end must be IPv4 addresses")
	}
	if ones, bits := p.Start.Net.Mask.Size(); bits != 32 || ones == 0 {
		return errors.New("pool start needs a prefix length, e.g. 10.0.0.100/24")
	}
	if !p.Start.Net.Contains(end) {
		return fmt.Errorf("pool end %s is not in %s", end, p.Start.Net.String())
	}
	if bytes.Compare(start, end) > 0 {
		return errors.New("pool start is after its end")
	}
	// In networks larger than /31, the first and last address are the
	// network and broadcast addresses: no machine can have them.
	if ones, _ := p.Start.Net.Mask.Size(); ones < 31 {
		network := start.Mask(p.Start.Net.Mask)
		broadcast := make(net.IP, 4)
		for i := range broadcast {
			broadcast[i] = network[i] | ^p.Start.Net.Mask[len(p.Start.Net.Mask)-4+i]
		}
		if start.Equal(network) || end.Equal(broadcast) {
			return fmt.Errorf("pool must not include the network address %s or the broadcast address %s", network, broadcast)
		}
	}
	return nil
}

// Validate checks what a profile needs to be stored and used.
func (p Profile) Validate(rootPath string) error {
	if p.ID == "" {
		return errors.New("profile ID cannot be empty")
	}
	if p.Pool != nil {
		if err := p.Pool.validate(); err != nil {
			return err
		}
	}
	return Manifest{Mounts: p.Mounts}.Validate(rootPath)
}

// ProfileFromYaml parses and validates a profile. Unknown keys are an error.
func ProfileFromYaml(content []byte, rootPath string) (p Profile, err error) {
	if err = yaml.UnmarshalStrict(content, &p); err != nil {
		return p, err
	}
	return p, p.Validate(rootPath)
}

func ProfileFromJson(content []byte, rootPath string) (p Profile, err error) {
	if err = json.Unmarshal(content, &p); err != nil {
		return p, err
	}
	return p, p.Validate(rootPath)
}

// WithProfile returns the manifest as the servers use it: m, with what it
// leaves unset taken from p.
//   - Domain, LeaseDuration and BootFilename: from p when empty or zero in m.
//   - DNS, Router and NTP: p's list when m has none.
//   - Ipxe: on when on in either (a manifest cannot turn it off again).
//   - Mounts: m's, then p's, except those of p for a path m already mounts
//     (same path and same pathIsPrefix).
//   - Vars: p's, with m's set over them (key by key, not deeply).
//
// ID, IPv4, Hostname, MAC, Suspended and Profile are always m's. m itself is
// not changed; the result shares no slices or maps with m that it modifies.
func (m Manifest) WithProfile(p *Profile) Manifest {
	if p == nil {
		return m
	}
	if m.Domain == "" {
		m.Domain = p.Domain
	}
	if m.LeaseDuration == 0 {
		m.LeaseDuration = p.LeaseDuration
	}
	if m.BootFilename == "" {
		m.BootFilename = p.BootFilename
	}
	if len(m.DNS) == 0 {
		m.DNS = p.DNS
	}
	if len(m.Router) == 0 {
		m.Router = p.Router
	}
	if len(m.NTP) == 0 {
		m.NTP = p.NTP
	}
	m.Ipxe = m.Ipxe || p.Ipxe

	if len(p.Mounts) > 0 {
		mounts := make([]Mount, 0, len(m.Mounts)+len(p.Mounts))
		mounts = append(mounts, m.Mounts...)
		for _, pm := range p.Mounts {
			if !hasMount(m.Mounts, pm) {
				mounts = append(mounts, pm)
			}
		}
		m.Mounts = mounts
	}

	if len(p.Vars) > 0 {
		vars := make(map[string]interface{}, len(p.Vars)+len(m.Vars))
		maps.Copy(vars, p.Vars)
		maps.Copy(vars, m.Vars)
		m.Vars = vars
	}
	return m
}

func hasMount(mounts []Mount, want Mount) bool {
	wantPath, _ := cleanPath(want.Path)
	for _, mount := range mounts {
		if p, _ := cleanPath(mount.Path); p == wantPath && mount.PathIsPrefix == want.PathIsPrefix {
			return true
		}
	}
	return false
}

func (p *Profile) ToJson() ([]byte, error) {
	return json.MarshalIndent(p, "", "  ")
}
