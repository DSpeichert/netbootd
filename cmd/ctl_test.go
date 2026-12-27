package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DSpeichert/netbootd/config"
	"github.com/spf13/viper"
)

func TestCtlAPI(t *testing.T) {
	defer viper.Reset()
	t.Setenv("NETBOOTD_API_URL", "")
	t.Setenv("NETBOOTD_AUTHORIZATION", "")
	ctlURL, ctlAuthorization = "", ""

	viper.Set("api.port", 9001)
	viper.Set("api.authorization", "Bearer server")
	if u, a := ctlAPI(); u != "http://127.0.0.1:9001" || a != "Bearer server" {
		t.Errorf("from the server's config: %q %q", u, a)
	}
	viper.Set("address", "10.0.0.1")
	viper.Set("api.TLSCertificatePath", "/c")
	viper.Set("api.TLSPrivateKeyPath", "/k")
	if u, _ := ctlAPI(); u != "https://10.0.0.1:9001" {
		t.Errorf("with -a and TLS: %q", u)
	}
	viper.Set("ctl.url", "http://ctl:1")
	viper.Set("ctl.authorization", "Bearer ctl")
	if u, a := ctlAPI(); u != "http://ctl:1" || a != "Bearer ctl" {
		t.Errorf("ctl keys: %q %q", u, a)
	}
	// An API named outside netbootd.yml gets no token from it.
	t.Setenv("NETBOOTD_API_URL", "http://env:2")
	if u, a := ctlAPI(); u != "http://env:2" || a != "" {
		t.Errorf("environment URL: %q %q", u, a)
	}
	ctlURL = "http://flag:3"
	if u, a := ctlAPI(); u != "http://flag:3" || a != "" {
		t.Errorf("flag URL: %q %q", u, a)
	}
	ctlURL = ""
	t.Setenv("NETBOOTD_AUTHORIZATION", "Bearer env")
	if u, a := ctlAPI(); u != "http://env:2" || a != "Bearer env" {
		t.Errorf("environment: %q %q", u, a)
	}
	ctlURL, ctlAuthorization = "http://flag:3", "Bearer flag"
	defer func() { ctlURL, ctlAuthorization = "", "" }()
	if u, a := ctlAPI(); u != "http://flag:3" || a != "Bearer flag" {
		t.Errorf("flags: %q %q", u, a)
	}
}

func TestClientCommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"ctl", "manifests", "list"}, true},
		{[]string{"--debug", "ctl", "status"}, true},
		{[]string{"dashboard"}, true},
		{[]string{"server", "-m", "./examples/"}, false},
		{[]string{}, false},
	} {
		if got := clientCommand(tc.args); got != tc.want {
			t.Errorf("clientCommand(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// ctl reads the config strictly: a netbootd.yml others may write is ignored
// (checked before ctl does anything: the bad -o stops it before any request).
func TestCtlIgnoresWritableConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "netbootd.yml")
	os.WriteFile(path, []byte("ctl:\n  url: http://planted:1\n"), 0o644)
	os.Chmod(path, 0o666)
	saved, savedArgs := config.SearchPaths, os.Args
	t.Cleanup(func() {
		config.SearchPaths, os.Args = saved, savedArgs
		config.Strict, config.Unreadable, config.IgnoredErr, config.ReadErr = false, nil, nil, nil
		ctlOutput = ""
		rootCmd.SetArgs(nil)
		viper.Reset()
	})
	config.SearchPaths = []string{dir}
	// Through the command, as run.
	args := []string{"ctl", "status", "-o", "bogus"}
	os.Args = append([]string{"netbootd"}, args...)
	rootCmd.SetArgs(args)
	rootCmd.SetOut(io.Discard)
	rootCmd.Execute()
	if !config.Strict || config.IgnoredErr == nil || viper.GetString("ctl.url") != "" {
		t.Errorf("ctl read a world-writable netbootd.yml: Strict %v, IgnoredErr %v, ctl.url %q",
			config.Strict, config.IgnoredErr, viper.GetString("ctl.url"))
	}

	// The server reads it as found (running it is not an option here: the
	// hook cobra runs is called directly). Strict is set first, so a hook
	// that did not set it would show.
	viper.Reset()
	config.Strict, config.Unreadable, config.IgnoredErr, config.ReadErr = true, nil, nil, nil
	os.Args = []string{"netbootd", "server", "-m", "./examples/"}
	initConfig()
	if config.Strict || viper.GetString("ctl.url") != "http://planted:1" {
		t.Errorf("server: Strict %v, ctl.url %q", config.Strict, viper.GetString("ctl.url"))
	}
}

func TestWriteNote(t *testing.T) {
	perm := errors.New("open /etc/netbootd/netbootd.yml: permission denied")
	ign := errors.New("ignored: /w/netbootd.yml: writable by others (mode 0666)")
	none := errors.New("no netbootd.yml found")
	for _, tc := range []struct {
		ignored, unreadable, readErr error
		want                         string
	}{
		{nil, nil, nil, ""},
		{nil, perm, nil, ""}, // the server's skipped for the user's own: as before
		{nil, perm, none, "note: " + perm.Error() + ": going on without it\n"},
		{ign, nil, nil, "note: " + ign.Error() + ": using /home/u/netbootd.yml\n"},
		{ign, perm, nil, "note: " + ign.Error() + ": using /home/u/netbootd.yml\n"},
		{ign, perm, none, "note: " + ign.Error() + ": going on without it\n"},
	} {
		var b strings.Builder
		writeNote(&b, tc.ignored, tc.unreadable, tc.readErr, "/home/u/netbootd.yml")
		if b.String() != tc.want {
			t.Errorf("writeNote(%v, %v, %v) = %q, want %q", tc.ignored, tc.unreadable, tc.readErr, b.String(), tc.want)
		}
	}
}
