package manifest

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

const roundTripYAML = `id: host1
ipv4: 192.168.1.10/24
hostname: host1
mac:
  - aa:bb:cc:dd:ee:ff
dns:
  - 1.1.1.1
`

func TestIPWithNetString(t *testing.T) {
	m, err := ManifestFromYaml([]byte(roundTripYAML), "")
	if err != nil {
		t.Fatalf("ManifestFromYaml: %v", err)
	}
	if got := m.IPv4.String(); got != "192.168.1.10/24" {
		t.Errorf("String() = %q, want 192.168.1.10/24", got)
	}
	var empty IPWithNet
	if got := empty.String(); got != "" {
		t.Errorf("empty String() = %q, want empty", got)
	}
}

// A manifest served by the API must be accepted back by the API unchanged.
func TestManifestJSONRoundTrip(t *testing.T) {
	m, err := ManifestFromYaml([]byte(roundTripYAML), "")
	if err != nil {
		t.Fatalf("ManifestFromYaml: %v", err)
	}
	b, err := m.ToJson()
	if err != nil {
		t.Fatalf("ToJson: %v", err)
	}
	if !strings.Contains(string(b), `"192.168.1.10/24"`) {
		t.Errorf("JSON does not use CIDR notation for IPv4:\n%s", b)
	}
	m2, err := ManifestFromJson(b, "")
	if err != nil {
		t.Fatalf("ManifestFromJson(ToJson()): %v\n%s", err, b)
	}
	if !m2.IPv4.IP.Equal(m.IPv4.IP) || m2.IPv4.String() != m.IPv4.String() {
		t.Errorf("IPv4 after round trip = %v, want %v", m2.IPv4, m.IPv4)
	}
}

func TestManifestYAMLRoundTrip(t *testing.T) {
	m, err := ManifestFromYaml([]byte(roundTripYAML), "")
	if err != nil {
		t.Fatalf("ManifestFromYaml: %v", err)
	}
	b, err := m.ToYaml()
	if err != nil {
		t.Fatalf("ToYaml: %v", err)
	}
	if !strings.Contains(string(b), "ipv4: 192.168.1.10/24") {
		t.Errorf("YAML does not use CIDR notation for IPv4:\n%s", b)
	}
	m2, err := ManifestFromYaml(b, "")
	if err != nil {
		t.Fatalf("ManifestFromYaml(ToYaml()): %v\n%s", err, b)
	}
	if m2.IPv4.String() != "192.168.1.10/24" {
		t.Errorf("IPv4 after round trip = %v", m2.IPv4)
	}
}

// Older versions marshalled IPv4 as a struct; disk and sqlite stores may still
// hold manifests in that form, so it must keep decoding.
func TestManifestLegacyStructIPv4Decodes(t *testing.T) {
	legacy := `id: host1
ipv4:
  ip: 192.168.1.10
  net:
    ip: 192.168.1.0
    mask:
    - 255
    - 255
    - 255
    - 0
`
	var m Manifest
	if err := yaml.Unmarshal([]byte(legacy), &m); err != nil {
		t.Fatalf("Unmarshal legacy: %v", err)
	}
	if got := m.IPv4.String(); got != "192.168.1.10/24" {
		t.Errorf("legacy IPv4 = %q, want 192.168.1.10/24", got)
	}
	if got := m.IPv4.Netmask(); got != "255.255.255.0" {
		t.Errorf("legacy Netmask() = %q, want 255.255.255.0", got)
	}
}

func TestManifestJSONEmptyIPv4(t *testing.T) {
	b, err := json.Marshal(Manifest{ID: "x"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(b), `"IPv4":""`) {
		t.Errorf("empty IPv4 should marshal as empty string: %s", b)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
}
