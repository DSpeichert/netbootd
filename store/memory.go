package store

import (
	"fmt"
	"maps"
	"net"
	"sync"

	"github.com/DSpeichert/netbootd/manifest"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// memoryStore is the default backend: manifests live only in RAM and are lost
// on restart. It is also embedded (by composition) by the disk backend, which
// adds file persistence on top of the same indexes.
type memoryStore struct {
	// mapping Manifest ID to Manifest
	manifests map[string]*manifest.Manifest
	// mapping IP address (ipKey) to Manifest
	ip map[string]*manifest.Manifest
	// mapping MAC address to Manifest
	mac map[string]*manifest.Manifest
	// mapping Profile ID to Profile
	profiles map[string]*manifest.Profile

	logger zerolog.Logger
	mu     sync.RWMutex
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		manifests: make(map[string]*manifest.Manifest),
		ip:        make(map[string]*manifest.Manifest),
		mac:       make(map[string]*manifest.Manifest),
		profiles:  make(map[string]*manifest.Profile),
		logger:    log.With().Str("module", "store").Str("backend", "memory").Logger(),
	}
}

// NewMemoryStore returns an in-memory Store.
func NewMemoryStore(cfg Config) (Store, error) {
	return newMemoryStore(), nil
}

func (s *memoryStore) LoadFromDirectory(path, rootPath string) error {
	return loadFromDirectory(s.PutManifest, s.PutProfile, path, rootPath, false, s.logger)
}

func (s *memoryStore) PutManifest(m manifest.Manifest) error {
	if err := validateManifest(m); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if m.Profile != "" && s.profiles[m.Profile] == nil {
		return unknownProfile(m)
	}

	// Store a copy of the struct so a later mutation of the caller's Manifest
	// value does not reach into the store. Note this is a shallow copy: the
	// stored manifest still shares slice/map backing arrays with the caller,
	// which is acceptable because callers construct a fresh Manifest per Put.
	stored := m

	// Drop any stale index entries from a previous version of this ID before
	// re-indexing, so a changed IP/MAC does not leave a dangling lookup.
	if old, ok := s.manifests[m.ID]; ok {
		s.unindex(old)
	}

	s.manifests[stored.ID] = &stored
	s.ip[ipKey(stored.IPv4.IP)] = &stored
	for _, mac := range stored.MAC {
		s.mac[mac.String()] = &stored
	}
	return nil
}

func (s *memoryStore) ForgetManifest(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.manifests[id]
	if !ok {
		return nil
	}
	delete(s.manifests, id)
	s.unindex(m)
	return nil
}

// unindex removes a manifest's IP and MAC lookup entries. Caller holds s.mu.
func (s *memoryStore) unindex(m *manifest.Manifest) {
	delete(s.ip, ipKey(m.IPv4.IP))
	for _, mac := range m.MAC {
		delete(s.mac, mac.String())
	}
}

// SetSuspended changes only the flag, under the lock, so that it cannot
// bring back a manifest deleted, or undo a PUT stored, meanwhile.
func (s *memoryStore) SetSuspended(id string, suspended bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.manifests[id]
	if !ok {
		return nil
	}
	// A new value: Find hands out old, read without the lock.
	updated := *old
	updated.Suspended = suspended
	s.unindex(old)
	s.manifests[id] = &updated
	s.ip[ipKey(updated.IPv4.IP)] = &updated
	for _, mac := range updated.MAC {
		s.mac[mac.String()] = &updated
	}
	return nil
}

func (s *memoryStore) Find(id string) *manifest.Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.manifests[id]
}

func (s *memoryStore) FindByIP(ip net.IP) *manifest.Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ip[ipKey(ip)]
}

func (s *memoryStore) FindByMAC(mac net.HardwareAddr) *manifest.Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mac[mac.String()]
}

func (s *memoryStore) GetAll() map[string]*manifest.Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*manifest.Manifest, len(s.manifests))
	for k, v := range s.manifests {
		out[k] = v
	}
	return out
}

func (s *memoryStore) PutProfile(p manifest.Profile) error {
	if err := validateProfile(p); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profiles[p.ID] = &p
	return nil
}

func (s *memoryStore) ForgetProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.profileInUse(id); err != nil {
		return err
	}
	delete(s.profiles, id)
	return nil
}

// profileInUse returns ErrProfileInUse (naming a user) if a manifest names
// profile id. Caller holds s.mu.
func (s *memoryStore) profileInUse(id string) error {
	for _, m := range s.manifests {
		if m.Profile == id {
			return fmt.Errorf("%w by manifest %q", ErrProfileInUse, m.ID)
		}
	}
	return nil
}

func (s *memoryStore) FindProfile(id string) *manifest.Profile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.profiles[id]
}

func (s *memoryStore) GetAllProfiles() map[string]*manifest.Profile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.profiles)
}

func (s *memoryStore) Close() error { return nil }
