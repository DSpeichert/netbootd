package manifest

import (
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
