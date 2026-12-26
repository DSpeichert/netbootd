package cmd

import (
	"fmt"
	"os"

	"github.com/DSpeichert/netbootd/config"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	debug   bool
	trace   bool
	version string
	commit  string
	date    string
)

func init() {
	cobra.OnInitialize(initConfig)
	rootCmd.PersistentFlags().StringVarP(&config.ConfigFile, "config", "c", "", "config file to read instead of searching for netbootd.yml (format from its extension, YAML without one)")

	rootCmd.PersistentFlags().BoolVarP(&debug, "debug", "d", false, "enable debug logging")
	viper.BindPFlag("debug", rootCmd.PersistentFlags().Lookup("debug"))

	rootCmd.PersistentFlags().BoolVar(&trace, "trace", false, "enable trace logging")
	viper.BindPFlag("trace", rootCmd.PersistentFlags().Lookup("trace"))

	rootCmd.PersistentFlags().BoolVar(&config.ZeroLogJournalDDisabled, "disable-journal-logger", false, "disable zerolog journald logger")
	viper.BindPFlag("disable-journal-logger", rootCmd.PersistentFlags().Lookup("disable-journal-logger"))

	rootCmd.PersistentFlags().BoolVar(&config.ZeroLogNoColor, "no-color", false, "disable colored logging")
	viper.BindPFlag("no-color", rootCmd.PersistentFlags().Lookup("no-color"))

	rootCmd.PersistentFlags().BoolVar(&config.ZeroLogEnableJSONLogger, "enable-json-logger", false, "enable JSON logging")
	viper.BindPFlag("enable-json-logger", rootCmd.PersistentFlags().Lookup("enable-json-logger"))
}

var rootCmd = &cobra.Command{
	Use:   "netbootd",
	Short: "netbootd is a DHCP/TFTP/HTTP minion",
	Long: `A programmable all-inclusive provisioning server including DHCP, TFTP and HTTP capability.
Unlike heavy, complex solutions like Foreman, netbootd is very lightweight and without many features,
allows for complete flexibility in provisioning machines.`,
	Version: version + " (" + commit + ") built " + date,
}

// initConfig reads the config, strictly for the clients.
func initConfig() {
	config.Strict = clientCommand(os.Args[1:])
	config.InitConfig()
}

// clientCommand reports whether args run ctl or the dashboard: clients that
// send a token to the API their config names (see config.Strict).
func clientCommand(args []string) bool {
	c, _, err := rootCmd.Find(args)
	for ; err == nil && c != nil; c = c.Parent() {
		if c == ctlCmd || c == dashboardCmd {
			return true
		}
	}
	return false
}

func Execute() {
	// Errors are printed here, once, to stderr (cobra would print them too).
	rootCmd.SilenceErrors = true
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
