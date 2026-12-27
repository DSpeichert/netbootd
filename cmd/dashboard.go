package cmd

import (
	"github.com/DSpeichert/netbootd/tui"
	"github.com/spf13/cobra"
)

var dashboardCmd = &cobra.Command{
	Use:   "dashboard",
	Short: "Interactive terminal dashboard of a running netbootd",
	Long: `An interactive terminal dashboard of a running netbootd, through its HTTP
API: status; manifests, with their events and syslog lines as they come,
to suspend, edit (in $VISUAL or $EDITOR), make and delete; DHCP clients no
manifest has, to attach to a profile at its pool's next free address or
one typed in; profiles; and the server's configuration (read only).

The API and its Authorization header are found as for "netbootd ctl".`,
	Args: cobra.NoArgs,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		cmd.SilenceUsage = true
		noteUnreadable()
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := ctlClient()
		if err != nil {
			return err
		}
		return tui.Run(c)
	},
}

func init() {
	rootCmd.AddCommand(dashboardCmd)
	f := dashboardCmd.Flags()
	f.StringVar(&ctlURL, "api-url", "", "netbootd API URL, e.g. http://10.0.0.1:8081")
	f.StringVar(&ctlAuthorization, "authorization", "", "Authorization header value (prefer $NETBOOTD_AUTHORIZATION: flags show in ps)")
	f.StringVar(&ctlCACert, "ca-cert", "", "PEM file of CA certificates to trust for an https API")
}
