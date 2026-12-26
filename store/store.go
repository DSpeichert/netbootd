package store

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DSpeichert/netbootd/manifest"
	"github.com/rs/zerolog"
	yaml "gopkg.in/yaml.v2"
)

// ErrInvalidManifest wraps the validation errors PutManifest returns for
// client-supplied problems (missing ID/IPv4), so callers such as the HTTP API
// can distinguish a 400 Bad Request from a 500 backend failure.
var ErrInvalidManifest = errors.New("invalid manifest")

// ErrProfileInUse is returned by ForgetProfile while a manifest names the
// profile.
var ErrProfileInUse = errors.New("profile is in use")

// Config controls store backend selection and options.
type Config struct {
	// Backend selects the implementation: "memory" (default), "disk" or "sqlite".
	Backend string
	// DiskPath is the directory used when Backend == "disk".
	DiskPath string
	// SQLitePath is the database file path used when Backend == "sqlite".
	SQLitePath string
	// RootPath is passed to manifest validation when a backend restores
	// manifests from files at startup.
	RootPath string
}

// Store is a pluggable manifest store. Every protocol server (DHCP/TFTP/HTTP/
// Syslog/API) depends on this interface rather than a concrete type.
type Store interface {
	// LoadFromDirectory parses every YAML profile in the directory's profiles
	// subdirectory, then every YAML manifest in the directory, and upserts
	// them into the store. Used for the optional one-time startup import (-m).
	LoadFromDirectory(path string, rootPath string) error

	// PutManifest inserts or updates a manifest, keyed by ID. A manifest that
	// names a profile the store does not have is invalid.
	PutManifest(m manifest.Manifest) error

	// ForgetManifest removes a manifest by ID; it is a no-op if the ID is absent.
	ForgetManifest(id string) error

	// SetSuspended toggles a manifest's Suspended flag and persists the change.
	// It is a no-op if the ID is absent.
	SetSuspended(id string, suspended bool) error

	// Find returns a manifest by ID, or nil if not found.
	Find(id string) *manifest.Manifest

	// FindByIP returns a manifest by IPv4 address, or nil if not found.
	FindByIP(ip net.IP) *manifest.Manifest

	// FindByMAC returns a manifest by MAC address, or nil if not found.
	FindByMAC(mac net.HardwareAddr) *manifest.Manifest

	// GetAll returns every manifest keyed by ID.
	GetAll() map[string]*manifest.Manifest

	// PutProfile inserts or updates a profile, keyed by ID. Manifests that
	// name it see the change at once (lookups merge on read, see Effective).
	PutProfile(p manifest.Profile) error

	// ForgetProfile removes a profile by ID; it is a no-op if the ID is
	// absent, and fails with ErrProfileInUse while a manifest names it.
	ForgetProfile(id string) error

	// FindProfile returns a profile by ID, or nil if not found.
	FindProfile(id string) *manifest.Profile

	// GetAllProfiles returns every profile keyed by ID.
	GetAllProfiles() map[string]*manifest.Profile

	// Close releases backend resources (e.g. the sqlite handle).
	Close() error
}

// NewStore builds the Store implementation selected by cfg.Backend.
// An empty backend defaults to the in-memory store.
func NewStore(cfg Config) (Store, error) {
	switch cfg.Backend {
	case "", "memory":
		return NewMemoryStore(cfg)
	case "disk":
		return NewDiskStore(cfg)
	case "sqlite":
		return NewSQLiteStore(cfg)
	default:
		return nil, fmt.Errorf("unknown store backend %q (want memory, disk or sqlite)", cfg.Backend)
	}
}

// ipKey is the canonical map key for an IPv4/IPv6 address. Using a single
// helper keeps PutManifest, ForgetManifest and FindByIP in lock-step.
func ipKey(ip net.IP) string {
	if ip == nil {
		return ""
	}
	v16 := ip.To16()
	if v16 == nil {
		return ""
	}
	return string(v16)
}

// encodeManifest serializes a manifest for on-disk / in-db storage. YAML is
// used because manifest's custom types (IPWithNet, HardwareAddr) round-trip
// through YAML but not through encoding/json.
func encodeManifest(m manifest.Manifest) ([]byte, error) {
	return yaml.Marshal(m)
}

// decodeManifest reverses encodeManifest. It does not run Validate, since the
// bytes were produced by the store itself and rootPath is not available here.
func decodeManifest(b []byte) (manifest.Manifest, error) {
	var m manifest.Manifest
	err := yaml.Unmarshal(b, &m)
	return m, err
}

// ProfilesDir is the subdirectory of a manifest directory (-m, or the disk
// backend's directory) that holds profiles.
const ProfilesDir = "profiles"

// loadFromDirectory loads profiles from path's profiles subdirectory (if it
// exists) via putProfile, then every *.yml/*.yaml file in path as a manifest
// via put. It is shared by all backends' LoadFromDirectory, and restores the
// disk backend (restore: true). Restored profiles were validated when stored,
// so their localDir mounts are not checked against rootPath again: a profile
// that failed to load would take every manifest naming it along.
func loadFromDirectory(put func(manifest.Manifest) error, putProfile func(manifest.Profile) error,
	path, rootPath string, restore bool, logger zerolog.Logger) error {
	profiles := filepath.Join(path, ProfilesDir)
	if fi, err := os.Stat(profiles); err == nil && !fi.IsDir() {
		logger.Warn().Str("path", profiles).Msg("not a directory, no profiles loaded from it")
	} else if err == nil {
		err := loadYamlFiles(profiles, logger, func(b []byte) (string, error) {
			var p manifest.Profile
			var err error
			if restore {
				// Not strict either: a key this version does not know (an
				// edit, or a newer version's field) must not lose the profile.
				err = yaml.Unmarshal(b, &p)
			} else {
				p, err = manifest.ProfileFromYaml(b, rootPath)
			}
			if err != nil {
				return "", fmt.Errorf("cannot parse YAML profile: %w", err)
			}
			return p.ID, putProfile(p)
		})
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return loadYamlFiles(path, logger, func(b []byte) (string, error) {
		m, err := manifest.ManifestFromYaml(b, rootPath)
		if err != nil {
			return "", fmt.Errorf("cannot parse YAML manifest: %w", err)
		}
		return m.ID, put(m)
	})
}

// loadYamlFiles calls load for the contents of every *.yml/*.yaml file in
// dir; a file that cannot be read or loaded is logged and skipped.
func loadYamlFiles(dir string, logger zerolog.Logger, load func([]byte) (id string, err error)) error {
	items, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, item := range items {
		if !item.Type().IsRegular() ||
			(!strings.HasSuffix(item.Name(), ".yml") && !strings.HasSuffix(item.Name(), ".yaml")) {
			continue
		}
		file := filepath.Join(dir, item.Name())
		b, err := os.ReadFile(file)
		if err != nil {
			logger.Error().Err(err).Str("file", file).Msg("cannot open file")
			continue
		}
		id, err := load(b)
		if err != nil {
			logger.Error().Err(err).Str("file", file).Msg("cannot load file")
			continue
		}
		logger.Debug().Str("id", id).Str("file", file).Msg("loaded from file")
	}
	return nil
}

// Effective returns m as the protocol servers use it: merged with the profile
// it names (manifest.WithProfile), or m itself if it names none. A nil m
// gives nil. If the profile cannot be found (it cannot be removed while in
// use, so only through a failing backend) m is returned as it is.
func Effective(s Store, m *manifest.Manifest) *manifest.Manifest {
	if m == nil || m.Profile == "" {
		return m
	}
	p := s.FindProfile(m.Profile)
	if p == nil {
		return m
	}
	merged := m.WithProfile(p)
	return &merged
}

// NextFreeIP returns the first address of the profile's pool that no
// manifest uses, or an error if it has no pool or the pool is used up. It is
// a suggestion: the address is not reserved.
func NextFreeIP(s Store, p *manifest.Profile) (net.IP, error) {
	if p.Pool == nil {
		return nil, fmt.Errorf("profile %q has no address pool", p.ID)
	}
	used := map[string]bool{}
	for _, m := range s.GetAll() {
		used[ipKey(m.IPv4.IP)] = true
	}
	var free net.IP
	p.Pool.Addresses(func(ip net.IP) bool {
		if !used[ipKey(ip)] {
			free = ip
			return false
		}
		return true
	})
	if free == nil {
		return nil, fmt.Errorf("the address pool of profile %q is used up", p.ID)
	}
	return free, nil
}

// setSuspended is the shared SetSuspended implementation: read, mutate a copy,
// upsert. Routing through the store's own PutManifest means persistence is
// handled by whichever backend s is.
//
// It is important to copy *m before mutating: for the memory and disk
// backends, Find returns the same pointer stored in the internal index, which
// concurrent readers (Find/GetAll/FindByIP/FindByMAC) access without taking a
// write lock. Mutating it in place would race with those reads.
func setSuspended(s Store, id string, suspended bool) error {
	m := s.Find(id)
	if m == nil {
		return nil
	}
	updated := *m
	updated.Suspended = suspended
	return s.PutManifest(updated)
}

func validateProfile(p manifest.Profile) error {
	if err := p.Validate("/"); err != nil { // rootPath was checked when the profile was parsed
		return fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	if !validID.MatchString(p.ID) || p.ID == "." || p.ID == ".." {
		return fmt.Errorf("%w: profile ID %q must consist of letters, digits, '.', '_' and '-'", ErrInvalidManifest, p.ID)
	}
	return nil
}

// unknownProfile is the error for a manifest naming a missing profile.
func unknownProfile(m manifest.Manifest) error {
	return fmt.Errorf("%w: profile %q does not exist", ErrInvalidManifest, m.Profile)
}

// validateManifest checks the minimal invariants required for a manifest to
// be stored. Both memoryStore and diskStore call this so that diskStore can
// validate before writing to disk (see diskStore.PutManifest).
func validateManifest(m manifest.Manifest) error {
	if m.IPv4.IP == nil {
		return fmt.Errorf("%w: no IPv4 address provided", ErrInvalidManifest)
	}
	if m.ID == "" {
		return fmt.Errorf("%w: ID cannot be null", ErrInvalidManifest)
	}
	return nil
}

var validID = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidID reports whether id can name a manifest or profile in every backend.
func ValidID(id string) bool {
	return id != "." && id != ".." && validID.MatchString(id)
}

// manifestFilename maps a manifest ID to a file inside dir, rejecting IDs that
// could escape the directory (path traversal) or that are otherwise unsafe as a
// filename component.
func manifestFilename(dir, id string) (string, error) {
	if id == "" || id == "." || id == ".." || !validID.MatchString(id) {
		return "", fmt.Errorf("manifest ID %q is not a valid filename component", id)
	}
	p := filepath.Join(dir, id+".yml")
	if filepath.Dir(p) != filepath.Clean(dir) {
		return "", fmt.Errorf("manifest ID %q escapes the store directory", id)
	}
	return p, nil
}
