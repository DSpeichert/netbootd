package manifest

import (
	"net"
	"testing"
)

func TestClone(t *testing.T) {
	m := &Manifest{
		ID:     "a",
		DNS:    []net.IP{net.ParseIP("10.0.0.1")},
		Mounts: []Mount{{Path: "/x"}},
		Vars: map[string]interface{}{
			"m":  map[string]interface{}{"k": "v"},
			"mi": map[interface{}]interface{}{"k": "v"},
			"l":  []interface{}{map[string]interface{}{"k": "v"}},
			"s":  []string{"v"},
		},
	}
	c := m.Clone()
	c.ID = "b"
	c.DNS[0] = net.ParseIP("10.0.0.2")
	c.Mounts[0].Path = "/y"
	c.Vars["new"] = 1
	c.Vars["m"].(map[string]interface{})["k"] = "x"
	c.Vars["mi"].(map[interface{}]interface{})["k"] = "x"
	c.Vars["l"].([]interface{})[0].(map[string]interface{})["k"] = "x"
	c.Vars["s"].([]string)[0] = "x"
	if m.ID != "a" || !m.DNS[0].Equal(net.ParseIP("10.0.0.1")) || m.Mounts[0].Path != "/x" {
		t.Errorf("clone shares fields: %+v", m)
	}
	if _, ok := m.Vars["new"]; ok ||
		m.Vars["m"].(map[string]interface{})["k"] != "v" ||
		m.Vars["mi"].(map[interface{}]interface{})["k"] != "v" ||
		m.Vars["l"].([]interface{})[0].(map[string]interface{})["k"] != "v" ||
		m.Vars["s"].([]string)[0] != "v" {
		t.Errorf("clone shares Vars: %v", m.Vars)
	}
	if (&Manifest{}).Clone().Vars != nil {
		t.Error("nil Vars cloned to non-nil")
	}
}
