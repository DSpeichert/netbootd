package cmd

import (
	"testing"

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
