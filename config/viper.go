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
		if err := checkOwner(path, fi); err != nil {
			// Not read, and not skipped silently: the server stops on it
			// as on one it may not read.
			unreadable(err)
			continue
		}
		viper.SetConfigFile(path)
		err = viper.ReadInConfig()
		switch {
		case err == nil:
			return
		case errors.Is(err, fs.ErrPermission):
			// A netbootd.yml found that this user may not read, such as the
			// server's (it holds the API token): the server stops on it; a
			// client reads the next one found, or goes on without one.
			unreadable(err)
		default:
			fatalConfig(path, err)
		}
	}
	viper.SetConfigFile("")
	// Logged by the server once it has set up logging; clients (ctl) say
	// nothing.
	ReadErr = errNoConfig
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

// Unreadable is the first error reading a netbootd.yml that is there but may
// not be read (permission denied, on it or its directory), or is not used
// because another user owns it or others may write it, before the one read,
// if any: the server stops on it, as its own file must not be skipped.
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
