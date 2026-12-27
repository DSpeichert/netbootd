package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog/log"
	"github.com/spf13/viper"
)

var config Config

// ConfigFile, when set (by the --config flag), is the only config file read;
// otherwise netbootd.yml is searched for in the default locations.
var ConfigFile string

// Strict, set for the clients (ctl, dashboard) before InitConfig, reads a
// searched netbootd.yml only if this user or root owns it and others may not
// write it (see checkOwner): it names the API that a token given on the
// command line or in the environment is sent to, so one planted in a shared
// working directory must not be read. The server is not strict: run as root
// from a checkout or an unpacked release, its netbootd.yml is a user's.
var Strict bool

// SearchPaths are the directories searched, in order, for netbootd.yml
// (or netbootd.yaml) without --config.
var SearchPaths = []string{"/etc/netbootd", "$HOME/.config/netbootd", "."}

// https://github.com/spf13/viper
func InitConfig() {
	viper.SetDefault("store.backend", "memory")
	viper.SetDefault("store.diskPath", "/var/lib/netbootd/manifests/")
	viper.SetDefault("store.sqlitePath", "/var/lib/netbootd/manifests.sqlite3")

	viper.SetEnvPrefix("netbootd")
	viper.AutomaticEnv()

	if ConfigFile != "" {
		viper.SetConfigFile(ConfigFile)
		// The extension picks the format (yaml, json, toml, ...); YAML without one.
		if filepath.Ext(ConfigFile) == "" {
			viper.SetConfigType("yaml")
		}
		if err := viper.ReadInConfig(); err != nil {
			fatalConfig(ConfigFile, err)
		}
		return
	}

	// The first netbootd.yml (or .yaml) of the search paths that can be read
	// is the one; what stood in the way before it is Unreadable.
	for _, path := range candidates() {
		fi, err := os.Stat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			// A directory this user may not search, say.
			unreadable(err)
			continue
		case !fi.Mode().IsRegular():
			continue
		}
		if Strict {
			// The file is named to viper only once read, so that
			// ConfigFileUsed never names one refused.
			err = readChecked(path)
		} else {
			viper.SetConfigFile(path)
			err = viper.ReadInConfig()
		}
		switch {
		case err == nil:
			return
		case errors.Is(err, errNotOwned):
			// A client does not read it, and says so; the next one found
			// may still be.
			if IgnoredErr == nil {
				IgnoredErr = err
			}
		case errors.Is(err, fs.ErrPermission):
			// A netbootd.yml found that this user may not read, such as the
			// server's (it holds the API token): the server stops on it; a
			// client reads the next one found, or goes on without one.
			unreadable(err)
		default:
			fatalConfig(path, err)
		}
	}
	// Logged by the server once it has set up logging; clients (ctl) say
	// nothing.
	ReadErr = errNoConfig
}

var errNotOwned = errors.New("ignored")

// IgnoredErr is, for a Strict client, the first netbootd.yml found and not
// read for any reason but permission: another user owns it, others may write
// it, or it was gone, replaced or not a regular file when opened (one already
// not regular at the search's Stat is skipped silently).
var IgnoredErr error

// readChecked reads path into viper after checking, on the file it opened (so
// that it cannot be swapped between the check and the read, through a
// symlink, say), who owns it and who may write it.
func readChecked(path string) error {
	// Opened as found (relative, say): the working directory may not be
	// reachable by its absolute path. That is only for the messages, which
	// must say which directory.
	shown := path
	if abs, err := filepath.Abs(path); err == nil {
		shown = abs
	}
	// Non-blocking: a FIFO swapped in after the Stat would block the open.
	f, err := openNoBlock(path)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return err // as for the server: one this user may not read
	case err != nil:
		// Gone, or replaced (by a socket, a symlink loop) since the
		// search's Stat: ignored like a non-regular file, not fatal.
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return fmt.Errorf("%w: %s: %v", errNotOwned, shown, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: %s: %v", errNotOwned, shown, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s: not a regular file", errNotOwned, shown)
	}
	if err := checkOwner(shown, fi); err != nil {
		return fmt.Errorf("%w: %w", errNotOwned, err)
	}
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" {
		ext = "yaml"
	}
	viper.SetConfigType(ext)
	if err := viper.ReadConfig(f); err != nil {
		return fmt.Errorf("%s: %w", shown, err)
	}
	viper.SetConfigFile(shown)
	return nil
}

func unreadable(err error) {
	if Unreadable == nil {
		Unreadable = err
	}
}

// fatalConfig stops on a config file that cannot be read or parsed: running
// on defaults instead (no API token, the memory store) would be worse.
func fatalConfig(path string, err error) {
	fmt.Fprintf(os.Stderr, "error reading config file %s: %v\n", path, err)
	os.Exit(1)
}

// candidates are the paths searched for a config file, in order: only
// netbootd.yml and netbootd.yaml (viper's own search also takes
// netbootd.toml and the like, and a file named just netbootd: the binary
// itself, run from its directory).
func candidates() []string {
	var paths []string
	for _, dir := range SearchPaths {
		for _, name := range []string{"netbootd.yml", "netbootd.yaml"} {
			paths = append(paths, filepath.Join(os.ExpandEnv(dir), name))
		}
	}
	return paths
}

var errNoConfig = errors.New("no netbootd.yml found in " + strings.Join(SearchPaths, ", "))

// ReadErr is why no config file was read, if none was read.
var ReadErr error

// Unreadable is the first netbootd.yml found before the one read, if any,
// that may not be read (permission denied, on it or its directory): it stops
// the server, as its own file must not be skipped; a client reads the next
// one found.
var Unreadable error

// Read (or re-read) the config from external source
func Read() error {
	// https://github.com/spf13/viper#unmarshaling to struct
	return viper.Unmarshal(&config)
}

// Get copy of running config
func GetConfig() Config {
	return config
}

func Watch() {
	viper.WatchConfig()
	viper.OnConfigChange(func(e fsnotify.Event) {
		log.Info().
			Str("path", e.Name).
			Msg("Config file reloaded")
	})
}
