package config

import (
	"path/filepath"

	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog/log"
	"github.com/spf13/viper"
)

var config Config

// ConfigFile, when set (by the --config flag), is the only config file read;
// otherwise netbootd.yml is searched for in the default locations.
var ConfigFile string

// https://github.com/spf13/viper
func InitConfig() {
	if ConfigFile != "" {
		viper.SetConfigFile(ConfigFile)
		// The extension picks the format (yaml, json, toml, ...); YAML without one.
		if filepath.Ext(ConfigFile) == "" {
			viper.SetConfigType("yaml")
		}
	} else {
		viper.SetConfigName("netbootd")
		viper.SetConfigType("yaml")
		viper.AddConfigPath("/etc/netbootd/")
		viper.AddConfigPath("$HOME/.config/netbootd/")
		viper.AddConfigPath(".")
	}

	viper.SetDefault("store.backend", "memory")
	viper.SetDefault("store.diskPath", "/var/lib/netbootd/manifests/")
	viper.SetDefault("store.sqlitePath", "/var/lib/netbootd/manifests.sqlite3")

	viper.SetEnvPrefix("netbootd")
	viper.AutomaticEnv()

	err := viper.ReadInConfig()
	if err != nil && ConfigFile != "" {
		InitZeroLog()
		log.Fatal().Err(err).Str("path", ConfigFile).Msg("error reading config file")
	} else if err != nil {
		InitZeroLog()
		log.Debug().
			Err(err).
			Msg("error reading config file")
	}
}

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
