package store

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/DSpeichert/netbootd/manifest"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	yaml "gopkg.in/yaml.v2"
)

// diskStore keeps the same in-memory indexes as the memory backend and mirrors
// every mutation to a directory of per-manifest YAML files, so API-managed
// manifests survive a restart. On startup it restores whatever files already
// exist in the directory.
type diskStore struct {
	mem    *memoryStore
	dir    string
	logger zerolog.Logger
	mu     sync.Mutex // serializes file writes/removes
}

// NewDiskStore returns a disk-backed Store rooted at cfg.DiskPath. The
// directory is created if missing; existing manifests in it are restored.
func NewDiskStore(cfg Config) (Store, error) {
	if cfg.DiskPath == "" {
		return nil, errors.New("DiskPath is required for disk backend")
	}
	if err := os.MkdirAll(cfg.DiskPath, 0o755); err != nil {
		return nil, err
	}

	s := &diskStore{
		mem:    newMemoryStore(),
		dir:    cfg.DiskPath,
		logger: log.With().Str("module", "store").Str("backend", "disk").Logger(),
	}

	if err := os.MkdirAll(filepath.Join(cfg.DiskPath, ProfilesDir), 0o755); err != nil {
		return nil, err
	}
	// Restore previously persisted profiles and manifests. Errors on
	// individual files are logged by loadFromDirectory and skipped.
	if err := loadFromDirectory(s.mem.PutManifest, s.mem.PutProfile, s.dir, cfg.RootPath, true, s.logger); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *diskStore) LoadFromDirectory(path, rootPath string) error {
	return loadFromDirectory(s.PutManifest, s.PutProfile, path, rootPath, false, s.logger)
}

func (s *diskStore) PutManifest(m manifest.Manifest) error {
	if err := validateManifest(m); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Checked before writing; s.mu also keeps the profile from going away.
	if m.Profile != "" && s.mem.FindProfile(m.Profile) == nil {
		return unknownProfile(m)
	}

	// Write to disk before updating the in-memory index: if the write fails,
	// the index must stay exactly as it was, so a caller that sees an error
	// never has the store already serving the value it failed to persist.
	if err := s.writeFile(m); err != nil {
		return err
	}
	return s.mem.PutManifest(m)
}

func (s *diskStore) ForgetManifest(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.mem.Find(id) == nil {
		return nil
	}
	if err := s.mem.ForgetManifest(id); err != nil {
		return err
	}
	// A failure to remove the file must not fail the forget: the manifest is
	// already gone from the working set.
	if path, err := manifestFilename(s.dir, id); err != nil {
		s.logger.Error().Err(err).Str("id", id).Msg("cannot resolve manifest file for removal")
	} else if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		s.logger.Error().Err(err).Str("path", path).Msg("failed to remove manifest file")
	}
	return nil
}

// SetSuspended changes only the flag of the manifest as it is now, under
// s.mu like every other write, so that it cannot bring back a manifest
// deleted, or undo a PUT stored, meanwhile.
func (s *diskStore) SetSuspended(id string, suspended bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.mem.Find(id)
	if m == nil {
		return nil
	}
	updated := *m
	updated.Suspended = suspended
	if err := s.writeFile(updated); err != nil {
		return err
	}
	return s.mem.SetSuspended(id, suspended)
}

// writeFile persists a manifest as YAML. Caller holds s.mu.
func (s *diskStore) writeFile(m manifest.Manifest) error {
	path, err := manifestFilename(s.dir, m.ID)
	if err != nil {
		return err
	}
	b, err := encodeManifest(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

// writeFileAtomic replaces path with b through a temporary file in the same
// directory, so a crash or a full disk never leaves path empty or cut off
// (which, for a profile, would lose every manifest naming it on restore).
func writeFileAtomic(path string, b []byte) error {
	// The name does not embed path's (an ID can be near the file name limit);
	// the loaders skip it, as it does not end in .yml.
	f, err := os.CreateTemp(filepath.Dir(path), ".netbootd-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644&^umask)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

func (s *diskStore) PutProfile(p manifest.Profile) error {
	if err := validateProfile(p); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := manifestFilename(filepath.Join(s.dir, ProfilesDir), p.ID)
	if err != nil {
		return err
	}
	b, err := yaml.Marshal(p)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, b); err != nil {
		return err
	}
	return s.mem.PutProfile(p)
}

func (s *diskStore) ForgetProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mem.FindProfile(id) == nil {
		return nil
	}
	if err := s.mem.ForgetProfile(id); err != nil {
		return err
	}
	if path, err := manifestFilename(filepath.Join(s.dir, ProfilesDir), id); err != nil {
		s.logger.Error().Err(err).Str("id", id).Msg("cannot resolve profile file for removal")
	} else if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		s.logger.Error().Err(err).Str("path", path).Msg("failed to remove profile file")
	}
	return nil
}

func (s *diskStore) FindProfile(id string) *manifest.Profile         { return s.mem.FindProfile(id) }
func (s *diskStore) GetAllProfiles() map[string]*manifest.Profile    { return s.mem.GetAllProfiles() }
func (s *diskStore) Find(id string) *manifest.Manifest               { return s.mem.Find(id) }
func (s *diskStore) FindByIP(ip net.IP) *manifest.Manifest           { return s.mem.FindByIP(ip) }
func (s *diskStore) FindByMAC(m net.HardwareAddr) *manifest.Manifest { return s.mem.FindByMAC(m) }
func (s *diskStore) GetAll() map[string]*manifest.Manifest           { return s.mem.GetAll() }
func (s *diskStore) Close() error                                    { return nil }

// umask is the process's file mode creation mask, which writeFileAtomic
// applies itself because CreateTemp makes files 0600.
var umask = func() os.FileMode {
	m := syscall.Umask(0)
	syscall.Umask(m)
	return os.FileMode(m)
}()
