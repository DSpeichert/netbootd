package cmd

import (
	"net"
	"os"
	"os/signal"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/dhcpd"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/httpd"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	"github.com/DSpeichert/netbootd/syslogd"
	"github.com/DSpeichert/netbootd/tftpd"
	systemd "github.com/coreos/go-systemd/v22/daemon"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	addr         string
	ifname       string
	httpPort     int
	syslogPort   int
	apiPort      int
	apiTlsCert   string
	apiTlsKey    string
	manifestPath string
	rootPath     string
	storeBackend string
	diskPath     string
	sqlitePath   string
)

func init() {
	serverCmd.Flags().StringVarP(&addr, "address", "a", "", "IP address to listen on (DHCP, TFTP, HTTP)")
	viper.BindPFlag("address", serverCmd.Flags().Lookup("address"))

	serverCmd.Flags().IntVarP(&httpPort, "http-port", "p", 8080, "HTTP port to listen on")
	viper.BindPFlag("http.port", serverCmd.Flags().Lookup("http-port"))

	serverCmd.Flags().IntVarP(&syslogPort, "syslog-port", "s", 514, "Syslog port to listen on")
	viper.BindPFlag("syslog.port", serverCmd.Flags().Lookup("syslog-port"))

	serverCmd.Flags().IntVarP(&apiPort, "api-port", "r", 8081, "HTTP API port to listen on")
	viper.BindPFlag("api.port", serverCmd.Flags().Lookup("api-port"))

	serverCmd.Flags().StringVar(&apiTlsCert, "api-tls-cert", "", "Path to TLS certificate API")
	viper.BindPFlag("api.TLSCertificatePath", serverCmd.Flags().Lookup("api-tls-cert"))

	serverCmd.Flags().StringVar(&apiTlsKey, "api-tls-key", "", "Path to TLS certificate for API")
	viper.BindPFlag("api.TLSPrivateKeyPath", serverCmd.Flags().Lookup("api-tls-key"))

	serverCmd.Flags().StringVarP(&ifname, "interface", "i", "", "interface to listen on, e.g. eth0 (DHCP)")
	viper.BindPFlag("interface", serverCmd.Flags().Lookup("interface"))

	serverCmd.Flags().StringVarP(&manifestPath, "manifests", "m", "", "optional directory of manifests to import into the store once at startup")
	viper.BindPFlag("manifestPath", serverCmd.Flags().Lookup("manifests"))

	serverCmd.Flags().StringVarP(&rootPath, "root", "", "", "if not given as an absolute path, a mount's path.localDir is relative to this directory")
	viper.BindPFlag("rootPath", serverCmd.Flags().Lookup("root"))

	serverCmd.Flags().StringVar(&storeBackend, "store-backend", "", "store backend: memory (default), disk or sqlite")
	viper.BindPFlag("store.backend", serverCmd.Flags().Lookup("store-backend"))

	serverCmd.Flags().StringVar(&diskPath, "disk-path", "", "directory for the disk store backend")
	viper.BindPFlag("store.diskPath", serverCmd.Flags().Lookup("disk-path"))

	serverCmd.Flags().StringVar(&sqlitePath, "sqlite-path", "", "database file for the sqlite store backend")
	viper.BindPFlag("store.sqlitePath", serverCmd.Flags().Lookup("sqlite-path"))

	rootCmd.AddCommand(serverCmd)
}

var serverCmd = &cobra.Command{
	Use: "server",
	Run: func(cmd *cobra.Command, args []string) {
		// configure logging
		config.InitZeroLog()
		if viper.GetBool("trace") {
			zerolog.SetGlobalLevel(zerolog.TraceLevel)
		} else if viper.GetBool("debug") {
			zerolog.SetGlobalLevel(zerolog.DebugLevel)
		} else {
			zerolog.SetGlobalLevel(zerolog.InfoLevel)
		}
		if config.Unreadable != nil {
			// Running without it (no API token, other store) would be worse.
			log.Fatal().Err(config.Unreadable).Msg("cannot read the config file")
		}
		if config.ReadErr != nil {
			log.Debug().Err(config.ReadErr).Msg("no config file read")
		}

		// set up store per backend
		st, err := store.NewStore(store.Config{
			Backend:    viper.GetString("store.backend"),
			DiskPath:   viper.GetString("store.diskPath"),
			SQLitePath: viper.GetString("store.sqlitePath"),
			RootPath:   viper.GetString("rootPath"),
		})
		if err != nil {
			log.Fatal().Err(err).Msg("failed to initialize store")
		}
		defer st.Close()

		// Optional one-time import of a manifest directory into the store.
		if viper.GetString("manifestPath") != "" {
			log.Info().Str("path", viper.GetString("manifestPath")).Msg("Importing manifests")
			if err := st.LoadFromDirectory(viper.GetString("manifestPath"), viper.GetString("rootPath")); err != nil {
				log.Fatal().Err(err).Msg("Failed to import manifests")
			}
		}

		// What each manifest's machine did, served by the API's events and logs endpoints.
		journal := events.New(viper.GetInt("events.limit"))
		discovered := discovery.New(viper.GetInt("discovery.limit"))
		journal.Exists = func(id string) bool { return st.Find(id) != nil }
		counters := metrics.New(metrics.Gauges{
			Manifests: func() (total, suspended int) {
				all := st.GetAll()
				for _, m := range all {
					if m.Suspended {
						suspended++
					}
				}
				return len(all), suspended
			},
			Profiles: func() int { return len(st.GetAllProfiles()) },
			// GET /api/discovered drops clients that have a manifest by now
			// (made by a PUT, -m, or an attach racing their DHCP); so does this.
			Discovered: func() int {
				n := 0
				for _, c := range discovered.List() {
					if mac, err := net.ParseMAC(c.MAC); err == nil && st.FindByMAC(mac) == nil {
						n++
					}
				}
				return n
			},
		})

		hints := config.ServerHints{
			HttpPort:   viper.GetInt("http.port"),
			ApiPort:    viper.GetInt("api.port"),
			SyslogPort: viper.GetInt("syslog.port"),
		}

		// DHCP
		dhcpServer, err := dhcpd.NewServer(viper.GetString("address"), viper.GetString("interface"), st)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to create DHCP server")
		}
		dhcpServer.Events = journal
		dhcpServer.Discovered = discovered
		dhcpServer.HTTPPort = hints.HttpPort
		dhcpServer.Metrics = counters
		go dhcpServer.Serve()

		var addressIP net.IP
		addressIPStr := viper.GetString("address")
		// only parse addressIPStr if non-zero length
		if addressIPStr != "" {
			addressIP = net.ParseIP(addressIPStr)
			if addressIP == nil {
				log.Fatal().Msgf("Invalid address: %s", addressIPStr)
			}
		}

		// TFTP
		tftpServer, err := tftpd.NewServer(st, viper.GetString("rootPath"), hints)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to create TFTP server")
		}
		connTftp, err := net.ListenUDP("udp", &net.UDPAddr{
			IP:   addressIP,
			Port: 69, // TFTP
		})
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bind TFTP server")
		}
		tftpServer.SetLimits(viper.GetInt("tftp.maxTransfers"), viper.GetInt("tftp.maxTransfersPerIP"))
		tftpServer.Events = journal
		tftpServer.Metrics = counters
		go tftpServer.Serve(connTftp)

		// HTTP service
		httpServer, err := httpd.NewServer(st, viper.GetString("rootPath"), hints)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to create HTTP server")
		}
		httpServer.SetAuthorization(viper.GetString("api.authorization"))
		connHttp, err := net.ListenTCP("tcp", &net.TCPAddr{
			IP:   addressIP,
			Port: viper.GetInt("http.port"), // HTTP
		})
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bind HTTP API server")
		}
		httpServer.SetLimits(viper.GetInt("http.maxConns"), viper.GetInt("http.maxConnsPerIP"))
		httpServer.Events = journal
		httpServer.Metrics = counters
		go httpServer.Serve(connHttp)
		log.Info().Interface("addr", connHttp.Addr()).Msg("HTTP listening")

		// Syslog service
		syslogServer, err := syslogd.NewServer(st)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to create Syslog server")
		}
		syslogAddr := net.JoinHostPort(addressIPStr, viper.GetString("syslog.port"))
		err = syslogServer.ListenUDP(syslogAddr)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bind UDP Syslog server")
		}
		err = syslogServer.ListenTCP(syslogAddr)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bind TCP Syslog server")
		}
		syslogServer.SetLimits(viper.GetInt("syslog.maxConns"), viper.GetInt("syslog.maxConnsPerIP"))
		syslogServer.Events = journal
		syslogServer.Metrics = counters
		go syslogServer.Serve()
		log.Info().Interface("syslog", syslogAddr).Msg("Syslog listening...")

		// HTTP API service
		apiServer, err := api.NewServer(st, viper.GetString("api.authorization"), viper.GetString("rootPath"))
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to create HTTP API server")
		}
		apiServer.Events = journal
		apiServer.Version, apiServer.Started, apiServer.Config = version, time.Now(), config.Redacted
		apiServer.Discovered = discovered
		apiServer.Metrics = counters
		connApi, err := net.ListenTCP("tcp", &net.TCPAddr{
			IP:   addressIP,
			Port: viper.GetInt("api.port"), // HTTP
		})
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to bind API server")
		}
		if viper.GetString("api.TLSCertificatePath") != "" && viper.GetString("api.TLSPrivateKeyPath") != "" {
			log.Info().Interface("api", connApi.Addr()).Msg("HTTP API listening with TLS...")
			go func() {
				err := apiServer.ServeTLS(connApi, viper.GetString("api.TLSCertificatePath"), viper.GetString("api.TLSPrivateKeyPath"))
				log.Error().Err(err).Msg("Error initializing TLS HTTP API listener!")
			}()
		} else {
			log.Info().Interface("api", connApi.Addr()).Msg("HTTP API listening...")
			go func() {
				err := apiServer.Serve(connApi)
				log.Error().Err(err).Msg("Error initializing HTTP API listener!")
			}()
		}
		if viper.GetString("api.authorization") == "" {
			log.Warn().Interface("api", connApi.Addr()).Msg("API is running without authentication, and ?spoof= on boot HTTP is open: set Authorization in config!")
		}

		// notify systemd
		sent, err := systemd.SdNotify(true, "READY=1\n")
		if err != nil {
			log.Debug().Err(err).Msg("unable to send systemd daemon successful start message")
		} else if sent {
			log.Debug().Msg("systemd was notified.")
		} else {
			log.Debug().Msg("systemd notifications are not supported.")
		}

		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, os.Interrupt)
		<-sigs
	},
}
