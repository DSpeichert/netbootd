package dhcpd

import (
	"fmt"

	"github.com/insomniacslk/dhcp/dhcpv4"

	"github.com/u-root/uio/uio"
)

// Uint8 mirrors dhcpv4.Uint16
type Uint8 uint8

// ToBytes returns a serialized stream of bytes for this option.
func (o Uint8) ToBytes() []byte {
	buf := uio.NewBigEndianBuffer(nil)
	buf.Write8(uint8(o))
	return buf.Data()
}

// String returns a human-readable string for this option.
func (o Uint8) String() string {
	return fmt.Sprintf("%d", uint8(o))
}

// FromBytes decodes data into o as per RFC 2132, Section 9.10.
func (o *Uint8) FromBytes(data []byte) error {
	buf := uio.NewBigEndianBuffer(data)
	*o = Uint8(buf.Read8())
	return buf.FinError()
}

// iPXE reads its own settings from options encapsulated in option 175.
// See https://ipxe.org/cfg and src/include/ipxe/dhcp.h in iPXE.
const (
	ipxeEncapsulation = 175
	ipxeNoPxeDhcp     = 176 // ipxe.no-pxedhcp, uint8
)

// ipxeEncapsulatedOptions builds option 175 holding a single one-byte iPXE
// sub-option, e.g. ipxe.no-pxedhcp = 1 is 175 = [176, 1, 1].
func ipxeEncapsulatedOptions(code, value uint8) dhcpv4.Option {
	return dhcpv4.OptGeneric(dhcpv4.GenericOptionCode(ipxeEncapsulation), []byte{code, 1, value})
}
