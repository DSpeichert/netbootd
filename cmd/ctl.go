package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/client"
	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/events"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v2"
)

var (
	ctlURL           string
	ctlAuthorization string
	ctlCACert        string
	ctlOutput        string
)

var ctlCmd = &cobra.Command{
	Use:   "ctl",
	Short: "Manage a running netbootd through its API",
	Long: `Manage a running netbootd through its HTTP API: manifests, profiles,
discovered DHCP clients, events and logs.

The API is found from --api-url, else $NETBOOTD_API_URL, else ctl.url in
netbootd.yml, else the server's own API from netbootd.yml: api.port (https if
its TLS certificate and key are set) on address's IP or 127.0.0.1.

The Authorization header comes from --authorization, else
$NETBOOTD_AUTHORIZATION; else, from netbootd.yml, only for the API it is for:
ctl.authorization for ctl.url, api.authorization (else ctl.authorization) for
the server's own API. So on the server's host its netbootd.yml is enough, and
a token in it is never sent to an API named by --api-url or $NETBOOTD_API_URL.`,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// An API error is not a usage error: print it alone.
		cmd.SilenceUsage = true
		noteUnreadable()
		switch ctlOutput {
		case "", "table", "yaml", "json":
			return nil
		}
		return fmt.Errorf("unknown output format %q (table, yaml, json)", ctlOutput)
	},
}

func init() {
	rootCmd.AddCommand(ctlCmd)
	f := ctlCmd.PersistentFlags()
	f.StringVar(&ctlURL, "api-url", "", "netbootd API URL, e.g. http://10.0.0.1:8081")
	f.StringVar(&ctlAuthorization, "authorization", "", "Authorization header value, e.g. \"Bearer <token>\" (prefer $NETBOOTD_AUTHORIZATION: flags show in ps)")
	f.StringVar(&ctlCACert, "ca-cert", "", "PEM file of CA certificates to trust for an https API")
	f.StringVarP(&ctlOutput, "output", "o", "", "output format: table (lists, events), yaml (single items) or json (for programs: values as the server sent them)")

	manifestsCmd := &cobra.Command{Use: "manifests", Aliases: []string{"manifest", "m"}, Short: "List, show, apply, delete and suspend manifests"}
	ctlCmd.AddCommand(manifestsCmd)
	manifestsCmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List manifests", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return ctlManifestsList(cmd.Context()) },
	})
	var effective bool
	get := &cobra.Command{
		Use: "get <id>", Short: "Show a manifest (as stored; --effective: merged with its profile)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/api/manifests/" + url.PathEscape(args[0])
			if effective {
				path += "?effective=true"
			}
			return ctlShow(cmd.Context(), path)
		},
	}
	get.Flags().BoolVar(&effective, "effective", false, "merge in the manifest's profile")
	manifestsCmd.AddCommand(get)
	manifestsCmd.AddCommand(applyCmd("manifests", "Create or replace a manifest from a YAML or JSON file (- for stdin)"))
	manifestsCmd.AddCommand(&cobra.Command{
		Use: "delete <id>", Short: "Delete a manifest", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctlDo(cmd.Context(), "DELETE", "/api/manifests/"+url.PathEscape(args[0]), nil, "")
		},
	})
	for _, suspend := range []bool{true, false} {
		suspend := suspend
		use, short := "suspend <id>", "Suspend a manifest's boot: its machine gets no boot file"
		if !suspend {
			use, short = "unsuspend <id>", "Unsuspend a manifest's boot"
		}
		manifestsCmd.AddCommand(&cobra.Command{
			Use: use, Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := ctlClient()
				if err != nil {
					return err
				}
				return c.SetSuspended(cmd.Context(), args[0], suspend)
			},
		})
	}

	profilesCmd := &cobra.Command{Use: "profiles", Aliases: []string{"profile", "p"}, Short: "List, show, apply and delete profiles"}
	ctlCmd.AddCommand(profilesCmd)
	profilesCmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List profiles", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return ctlProfilesList(cmd.Context()) },
	})
	profilesCmd.AddCommand(&cobra.Command{
		Use: "get <id>", Short: "Show a profile", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctlShow(cmd.Context(), "/api/profiles/"+url.PathEscape(args[0]))
		},
	})
	profilesCmd.AddCommand(applyCmd("profiles", "Create or replace a profile from a YAML or JSON file (- for stdin)"))
	profilesCmd.AddCommand(&cobra.Command{
		Use: "delete <id>", Short: "Delete a profile (not one a manifest names)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctlDo(cmd.Context(), "DELETE", "/api/profiles/"+url.PathEscape(args[0]), nil, "")
		},
	})
	profilesCmd.AddCommand(&cobra.Command{
		Use: "next-ip <id>", Short: "Show the next free address of a profile's pool", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := ctlClient()
			if err != nil {
				return err
			}
			ip, err := c.NextIP(cmd.Context(), args[0])
			if err == nil {
				fmt.Println(ip)
			}
			return err
		},
	})

	discoveredCmd := &cobra.Command{Use: "discovered", Aliases: []string{"d"}, Short: "DHCP clients no manifest has: list, forget, attach to a profile"}
	ctlCmd.AddCommand(discoveredCmd)
	discoveredCmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List discovered clients, most recently seen first", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return ctlDiscoveredList(cmd.Context()) },
	})
	discoveredCmd.AddCommand(&cobra.Command{
		Use: "forget <mac>", Short: "Drop a client from the list", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := ctlClient()
			if err != nil {
				return err
			}
			return c.Forget(cmd.Context(), args[0])
		},
	})
	var attachReq api.AttachRequest
	attach := &cobra.Command{
		Use: "attach <mac> --profile <profile>", Short: "Make a manifest for a client from a profile, with an address from its pool", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := ctlClient()
			if err != nil {
				return err
			}
			m, err := c.Attach(cmd.Context(), args[0], attachReq)
			if err != nil {
				return err
			}
			fmt.Printf("manifest %s: %s at %s\n", m.ID, args[0], m.IPv4.String())
			return nil
		},
	}
	attach.Flags().StringVar(&attachReq.Profile, "profile", "", "profile to attach the client to (required)")
	attach.Flags().StringVar(&attachReq.ID, "id", "", "manifest ID (default: the client's hostname, else mac-<hex>)")
	attach.Flags().StringVar(&attachReq.Hostname, "hostname", "", "hostname (default: the client's, else the ID)")
	attach.Flags().StringVar(&attachReq.IPv4, "ipv4", "", "address, with or without a prefix length (default: the pool's next free one)")
	_ = attach.MarkFlagRequired("profile")
	discoveredCmd.AddCommand(attach)

	for _, logs := range []bool{false, true} {
		logs := logs
		var follow bool
		var types []string
		var limit int
		c := &cobra.Command{
			Use: "events <manifest>", Short: "Show a manifest's events (DHCP, TFTP, HTTP, syslog, ...)", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return ctlEvents(cmd.Context(), args[0], logs, client.EventQuery{Types: types}, limit, follow)
			},
		}
		if logs {
			c.Use, c.Short = "logs <manifest>", "Show a manifest's syslog messages"
		} else {
			c.Flags().StringSliceVarP(&types, "type", "t", nil, "only events of these types (dhcp, tftp, http, syslog, suspend, unsuspend, report, attach)")
		}
		c.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new ones as they come")
		c.Flags().IntVarP(&limit, "lines", "n", 0, "only the latest this many (0: all the server keeps)")
		ctlCmd.AddCommand(c)
	}

	ctlCmd.AddCommand(&cobra.Command{
		Use: "status", Short: "Show the server's version, counts and configuration (secrets left out)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return ctlStatus(cmd.Context()) },
	})
}

// noteUnreadable says on stderr why a netbootd.yml found was not read: one
// ignored for who owns or may write it (the user may well have meant it to
// be read), and which one is read instead; or, when none is read, one this
// user may not read (such as the server's). A file of the server's skipped
// for another one is not mentioned.
func noteUnreadable() {
	writeNote(os.Stderr, config.IgnoredErr, config.Unreadable, config.ReadErr, viper.ConfigFileUsed())
}

func writeNote(w io.Writer, ignored, unreadable, readErr error, used string) {
	switch {
	case ignored != nil && readErr == nil:
		fmt.Fprintf(w, "note: %v: using %s\n", ignored, used)
	case ignored != nil:
		fmt.Fprintf(w, "note: %v: going on without it\n", ignored)
	case unreadable != nil && readErr != nil:
		fmt.Fprintf(w, "note: %v: going on without it\n", unreadable)
	}
}

// ctlClient makes an API client from the flags, environment and config.
func ctlClient() (*client.Client, error) {
	u, auth := ctlAPI()
	return client.New(u, auth, ctlCACert)
}

// ctlAPI is the API URL and Authorization header to use: see ctlCmd.Long.
// A token from netbootd.yml goes only to the API it is for: ctl.authorization
// to ctl.url (or the server's own API), api.authorization only to the
// server's own API, not to an API named by --api-url or $NETBOOTD_API_URL.
func ctlAPI() (string, string) {
	explicit := first(ctlAuthorization, os.Getenv("NETBOOTD_AUTHORIZATION"))
	if u := first(ctlURL, os.Getenv("NETBOOTD_API_URL")); u != "" {
		return u, explicit
	}
	if u := viper.GetString("ctl.url"); u != "" {
		return u, first(explicit, viper.GetString("ctl.authorization"))
	}
	// The server's own API, from its configuration.
	port := viper.GetInt("api.port")
	if port == 0 {
		port = 8081
	}
	scheme := "http"
	if viper.GetString("api.TLSCertificatePath") != "" && viper.GetString("api.TLSPrivateKeyPath") != "" {
		scheme = "https"
	}
	host := "127.0.0.1"
	if a := net.ParseIP(viper.GetString("address")); a != nil && !a.IsUnspecified() {
		host = a.String()
	}
	u := scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
	return u, first(explicit, viper.GetString("api.authorization"), viper.GetString("ctl.authorization"))
}

func first(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func ctlDo(ctx context.Context, method, path string, body []byte, contentType string) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	_, _, err = c.Do(ctx, method, path, "json", body, contentType)
	return err
}

// ctlShow prints one item as the server sends it: YAML, or JSON with -o json.
func ctlShow(ctx context.Context, path string) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	accept := "yaml"
	if ctlOutput == "json" {
		accept = "json"
	}
	b, _, err := c.Do(ctx, "GET", path, accept, nil, "")
	if err != nil {
		return err
	}
	os.Stdout.Write(b)
	if len(b) > 0 && b[len(b)-1] != '\n' {
		fmt.Println()
	}
	return nil
}

// printAs prints v as JSON or YAML when -o asks for it, reporting whether it
// did; lists otherwise print a table.
func printAs(v interface{}) (bool, error) {
	switch ctlOutput {
	case "", "table":
		return false, nil
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return true, enc.Encode(v)
	case "yaml":
		b, err := yaml.Marshal(v)
		if err == nil {
			_, err = os.Stdout.Write(b)
		}
		return true, err
	default:
		return true, fmt.Errorf("unknown output format %q (table, yaml, json)", ctlOutput)
	}
}

func table() *tabwriter.Writer {
	return tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
}

func ctlManifestsList(ctx context.Context) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	all, err := c.Manifests(ctx)
	if err != nil {
		return err
	}
	if done, err := printAs(all); done {
		return err
	}
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tw := table()
	fmt.Fprintln(tw, "ID\tHOSTNAME\tIPV4\tMAC\tPROFILE\tBOOT")
	for _, id := range ids {
		m := all[id]
		macs := make([]string, len(m.MAC))
		for i, mac := range m.MAC {
			macs[i] = mac.String()
		}
		boot := "enabled"
		if m.Suspended {
			boot = "suspended"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", client.Clean(m.ID), client.Clean(m.Hostname), m.IPv4.String(), strings.Join(macs, ","), client.Clean(m.Profile), boot)
	}
	return tw.Flush()
}

func ctlProfilesList(ctx context.Context) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	all, err := c.Profiles(ctx)
	if err != nil {
		return err
	}
	if done, err := printAs(all); done {
		return err
	}
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tw := table()
	fmt.Fprintln(tw, "ID\tPOOL\tBOOT FILE\tMOUNTS\tDESCRIPTION")
	for _, id := range ids {
		p := all[id]
		pool := "-"
		if p.Pool != nil {
			pool = p.Pool.Start.String() + " - " + p.Pool.End.String()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", client.Clean(p.ID), pool, client.Clean(p.BootFilename), len(p.Mounts), client.Clean(p.Description))
	}
	return tw.Flush()
}

func ctlDiscoveredList(ctx context.Context) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	list, err := c.Discovered(ctx)
	if err != nil {
		return err
	}
	if done, err := printAs(list); done {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "MAC\tLAST SEEN\tCOUNT\tHOSTNAME\tVENDOR CLASS\tARCH\tINTERFACE")
	for _, d := range list {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", client.Clean(d.MAC), ago(d.LastSeen), d.Count, client.Clean(d.Hostname),
			client.Clean(d.VendorClass), client.Clean(d.Arch), client.Clean(d.Interface))
	}
	return tw.Flush()
}

func ctlStatus(ctx context.Context) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	st, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if ctlOutput == "" || ctlOutput == "table" {
		ctlOutput = "yaml"
	}
	_, err = printAs(st)
	return err
}

// ctlEvents prints a manifest's events (or logs), only the latest lines if
// not 0, then, with follow, new ones as they come, until interrupted. With
// -o json each event is a JSON object on a line of its own; with -o yaml an
// item of one YAML list.
func ctlEvents(ctx context.Context, id string, logs bool, q client.EventQuery, lines int, follow bool) error {
	c, err := ctlClient()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	get := c.Events
	if logs {
		get = c.Logs
	}
	enc := json.NewEncoder(os.Stdout)
	for {
		list, next, err := get(ctx, id, q)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		// The server's limit keeps the oldest: take the latest here.
		if lines > 0 && len(list) > lines {
			list = list[len(list)-lines:]
		}
		lines = 0
		for _, e := range list {
			switch ctlOutput {
			case "json":
				err = enc.Encode(e)
			case "yaml":
				var b []byte
				if b, err = yaml.Marshal([]events.Event{e}); err == nil {
					_, err = os.Stdout.Write(b)
				}
			default:
				printEvent(os.Stdout, e, logs)
			}
			if err != nil {
				return err
			}
		}
		if !follow {
			return nil
		}
		q.After, q.Wait = next, 5*time.Minute
	}
}

func printEvent(w io.Writer, e events.Event, logs bool) {
	t := e.Time.Local().Format("2006-01-02 15:04:05")
	if logs {
		fmt.Fprintf(w, "%s %s\n", t, client.Clean(e.Message))
		return
	}
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var fields strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&fields, " %s=%s", client.Clean(k), client.Clean(e.Fields[k]))
	}
	fmt.Fprintf(w, "%s %-9s %s%s\n", t, client.Clean(e.Type), client.Clean(e.Message), fields.String())
}

func ago(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	if t.IsZero() || d < 0 {
		return "-"
	}
	return d.String() + " ago"
}

// applyCmd PUTs a manifest or profile from a file, under the file's id. A
// profile file may leave it out and have --id name it; for a manifest the
// file must have it. --id that differs from the file's is refused.
func applyCmd(kind, short string) *cobra.Command {
	var file, id string
	c := &cobra.Command{
		Use: "apply -f <file>", Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			body, isJSON, err := readInput(file)
			if err != nil {
				return err
			}
			docID, err := client.DocumentID(body, isJSON)
			switch {
			case errors.Is(err, client.ErrNoID) && id != "" && kind == "profiles":
				// A profile without an id: the path names it.
			case err != nil:
				return err
			case id != "" && id != docID:
				return fmt.Errorf("--id %s differs from the file's id %s", id, docID)
			default:
				id = docID
			}
			ct := "text/yaml"
			if isJSON {
				ct = "application/json"
			}
			if err := ctlDo(cmd.Context(), "PUT", "/api/"+kind+"/"+url.PathEscape(id), body, ct); err != nil {
				return err
			}
			fmt.Printf("%s %s applied\n", strings.TrimSuffix(kind, "s"), id)
			return nil
		},
	}
	c.Flags().StringVarP(&file, "file", "f", "", "YAML or JSON file (.json: JSON), - for stdin (YAML unless it starts with {)")
	if kind == "profiles" {
		c.Flags().StringVar(&id, "id", "", "ID, if the file has none")
	}
	_ = c.MarkFlagRequired("file")
	return c
}

func readInput(file string) ([]byte, bool, error) {
	var b []byte
	var err error
	if file == "-" {
		b, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20+1))
	} else {
		b, err = os.ReadFile(file)
	}
	if err != nil {
		return nil, false, err
	}
	isJSON := strings.EqualFold(filepath.Ext(file), ".json") ||
		(file == "-" && strings.HasPrefix(strings.TrimSpace(string(b)), "{"))
	return b, isJSON, nil
}
