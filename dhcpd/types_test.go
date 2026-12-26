package dhcpd

import (
	"bytes"
	"testing"
)

func TestIpxeNoPxeDhcpEncoding(t *testing.T) {
	opt := ipxeEncapsulatedOptions(ipxeNoPxeDhcp, 1)
	if opt.Code.Code() != 175 {
		t.Errorf("option code = %d, want 175", opt.Code.Code())
	}
	// Sub-option 176, length 1, value 1: iPXE reads it as a uint8.
	if got, want := opt.Value.ToBytes(), []byte{176, 1, 1}; !bytes.Equal(got, want) {
		t.Errorf("option 175 value = %v, want %v", got, want)
	}
}
