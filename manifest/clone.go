package manifest

import "slices"

// Clone returns a copy of m that a content template can change without
// changing m: Vars is copied deeply (Sprig's set, unset and merge change maps
// in place, and append may write into a shared slice's spare capacity), and
// the slices are copied too. The store hands out shared *Manifest values, read
// concurrently without a lock, so a template must never run against one.
func (m *Manifest) Clone() *Manifest {
	c := *m
	c.MAC = slices.Clone(m.MAC)
	c.DNS = slices.Clone(m.DNS)
	c.Router = slices.Clone(m.Router)
	c.NTP = slices.Clone(m.NTP)
	c.Mounts = slices.Clone(m.Mounts)
	if m.Vars != nil {
		c.Vars, _ = deepCopy(m.Vars).(map[string]interface{})
	}
	return &c
}

// deepCopy copies the maps and slices that YAML and JSON decoding produce.
func deepCopy(v interface{}) interface{} {
	switch v := v.(type) {
	case map[string]interface{}:
		c := make(map[string]interface{}, len(v))
		for k, e := range v {
			c[k] = deepCopy(e)
		}
		return c
	case map[interface{}]interface{}:
		c := make(map[interface{}]interface{}, len(v))
		for k, e := range v {
			c[k] = deepCopy(e)
		}
		return c
	case []interface{}:
		c := make([]interface{}, len(v))
		for i, e := range v {
			c[i] = deepCopy(e)
		}
		return c
	case []string:
		return slices.Clone(v)
	case []byte:
		return slices.Clone(v)
	default:
		return v
	}
}
