package manifest

import (
	"fmt"
	"net"
	"strconv"
)

type IPWithNet struct {
	IP  net.IP
	Net net.IPNet
}

// String returns the address in CIDR notation, e.g. 192.168.1.10/24.
func (n IPWithNet) String() string {
	if n.IP == nil {
		return ""
	}
	if ones, bits := n.Net.Mask.Size(); bits > 0 {
		return n.IP.String() + "/" + strconv.Itoa(ones)
	}
	return n.IP.String()
}

// MarshalText implements encoding.TextMarshaler using CIDR notation, the same
// form UnmarshalText accepts, so manifests round-trip through JSON and YAML.
// It has a value receiver so that yaml.v2 (which only checks the value) uses it.
// Struct-form YAML written by older versions still decodes, field by field.
func (n IPWithNet) MarshalText() ([]byte, error) {
	return []byte(n.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (n *IPWithNet) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*n = IPWithNet{}
		return nil
	}

	ip, ipnet, err := net.ParseCIDR(string(text))
	if err != nil {
		return err
	}
	*n = IPWithNet{
		IP:  ip,
		Net: *ipnet,
	}
	return nil
}

func (n *IPWithNet) Netmask() string {
	return net.IP(n.Net.Mask).String()
}

// CheckHost returns an error unless n is an IPv4 address a machine can be
// given: a 4-byte IPv4 network with a prefix length of 1 to 32, an address
// that is not unspecified, loopback, multicast or the limited broadcast, and,
// in networks larger than /31, not the network or broadcast address.
func (n IPWithNet) CheckHost() error {
	ip := n.IP.To4()
	ones, bits := n.Net.Mask.Size()
	if ip == nil || len(n.Net.Mask) != net.IPv4len || bits != 32 || ones < 1 {
		return fmt.Errorf("%s is not an IPv4 address with a prefix length of 1 to 32", n)
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
		return fmt.Errorf("%s cannot be given to a machine", ip)
	}
	if ones < 31 {
		network := ip.Mask(n.Net.Mask)
		broadcast := make(net.IP, net.IPv4len)
		for i := range broadcast {
			broadcast[i] = network[i] | ^n.Net.Mask[i]
		}
		if ip.Equal(network) || ip.Equal(broadcast) {
			return fmt.Errorf("%s is the network or broadcast address of %s/%d", ip, network, ones)
		}
	}
	return nil
}
