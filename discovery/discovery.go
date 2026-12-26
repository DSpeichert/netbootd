// Package discovery remembers DHCP clients that no manifest matches, so that
// an operator can see what is trying to boot and attach it to a profile.
package discovery

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// DefaultLimit is how many clients a Registry keeps unless told otherwise.
const DefaultLimit = 256

// maxValueBytes bounds the strings a client sends that are kept.
const maxValueBytes = 255

// Client is what was last seen from one MAC address.
type Client struct {
	MAC       string    `json:"mac" yaml:"mac"`
	FirstSeen time.Time `json:"firstSeen" yaml:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen" yaml:"lastSeen"`
	// Count is the number of DHCP packets seen from this MAC.
	Count uint64 `json:"count" yaml:"count"`
	// MessageType of the last packet, e.g. DISCOVER.
	MessageType string `json:"messageType" yaml:"messageType"`
	// Hostname the client sent (option 12), if any.
	Hostname string `json:"hostname,omitempty" yaml:"hostname,omitempty"`
	// VendorClass (option 60), e.g. PXEClient:Arch:00007:UNDI:003016.
	VendorClass string `json:"vendorClass,omitempty" yaml:"vendorClass,omitempty"`
	// UserClass (option 77), e.g. iPXE.
	UserClass string `json:"userClass,omitempty" yaml:"userClass,omitempty"`
	// Arch is the client system architecture (option 93), e.g. "EFI x86-64".
	Arch string `json:"arch,omitempty" yaml:"arch,omitempty"`
	// Relay is the relay agent address (giaddr) when the packet came through one.
	Relay string `json:"relay,omitempty" yaml:"relay,omitempty"`
	// Interface the packet arrived on, if known.
	Interface string `json:"interface,omitempty" yaml:"interface,omitempty"`
}

// PXE reports whether the client said it is network booting (a PXE or UEFI
// HTTP boot vendor class, or iPXE).
func (c Client) PXE() bool {
	return strings.HasPrefix(c.VendorClass, "PXEClient") || strings.HasPrefix(c.VendorClass, "HTTPClient") || c.UserClass == "iPXE"
}

// Registry is a bounded, concurrency-safe set of Clients keyed by MAC. When
// full, a client makes room for a new one, or the new one is not kept (see
// makeRoom). A nil *Registry ignores
// everything, so servers can hold one unconditionally.
type Registry struct {
	mu      sync.Mutex
	limit   int
	clients map[string]*Client
	now     func() time.Time
}

// New returns a Registry keeping at most limit clients (DefaultLimit if
// limit <= 0).
func New(limit int) *Registry {
	if limit <= 0 {
		limit = DefaultLimit
	}
	return &Registry{limit: limit, clients: map[string]*Client{}, now: time.Now}
}

// Seen records a packet from c.MAC; c's other fields describe the packet
// (FirstSeen, LastSeen and Count are set by the registry).
func (r *Registry) Seen(c Client) {
	if r == nil || c.MAC == "" {
		return
	}
	c.Hostname, c.VendorClass, c.UserClass = clean(c.Hostname), clean(c.VendorClass), clean(c.UserClass)
	c.MessageType, c.Arch, c.Relay, c.Interface = clean(c.MessageType), clean(c.Arch), clean(c.Relay), clean(c.Interface)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	old := r.clients[c.MAC]
	if old == nil {
		if len(r.clients) >= r.limit && !r.makeRoom(c.PXE()) {
			return
		}
		c.FirstSeen = now
	} else {
		c.FirstSeen, c.Count = old.FirstSeen, old.Count
		// Keep what an earlier packet told and this one leaves out.
		if c.Hostname == "" {
			c.Hostname = old.Hostname
		}
		if c.VendorClass == "" {
			c.VendorClass = old.VendorClass
		}
		if c.Arch == "" {
			c.Arch = old.Arch
		}
	}
	c.LastSeen = now
	c.Count++
	r.clients[c.MAC] = &c
}

// makeRoom drops a client to make room for one that is (pxe) or is not
// network booting: the one seen longest ago among those not network booting
// (see Client.PXE), else the one seen longest ago, unless the newcomer is
// not booting either; then it reports false and the newcomer is not kept.
// A host sending DHCP from random MACs without a PXE vendor class so cannot
// push out the machines an operator wants to attach. Caller holds r.mu.
func (r *Registry) makeRoom(pxe bool) bool {
	var oldest *Client
	for _, c := range r.clients {
		if oldest == nil || oldest.PXE() && !c.PXE() ||
			oldest.PXE() == c.PXE() && c.LastSeen.Before(oldest.LastSeen) {
			oldest = c
		}
	}
	if oldest == nil || oldest.PXE() && !pxe {
		return false
	}
	delete(r.clients, oldest.MAC)
	return true
}

// List returns the clients, most recently seen first.
func (r *Registry) List() []Client {
	if r == nil {
		return []Client{}
	}
	r.mu.Lock()
	list := make([]Client, 0, len(r.clients))
	for _, c := range r.clients {
		list = append(list, *c)
	}
	r.mu.Unlock()
	slices.SortFunc(list, func(a, b Client) int {
		if c := b.LastSeen.Compare(a.LastSeen); c != 0 {
			return c
		}
		return strings.Compare(a.MAC, b.MAC)
	})
	return list
}

// Get returns the client with this MAC, if known.
func (r *Registry) Get(mac string) (Client, bool) {
	if r == nil {
		return Client{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.clients[mac]
	if !ok {
		return Client{}, false
	}
	return *c, true
}

// Forget drops a client, e.g. once a manifest was made for it.
func (r *Registry) Forget(mac string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, mac)
}

// clean makes a client-sent string valid UTF-8, at most maxValueBytes long,
// and not sharing memory with the packet. It drops control characters (C0,
// DEL and C1, which a terminal may act on), format characters such as
// bidirectional overrides, and line and paragraph separators, so a client
// cannot make a dashboard or a log show something it does not hold.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	if len(s) > maxValueBytes {
		n := maxValueBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return strings.Clone(s)
}

// Len returns how many clients are remembered.
func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.clients)
}
