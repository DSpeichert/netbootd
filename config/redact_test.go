package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestRedacted(t *testing.T) {
	defer viper.Reset()
	viper.Set("api.authorization", "Bearer x")
	viper.Set("api.port", 8081)
	viper.Set("ctl.url", "https://admin:hunter2@nb.example:8081/")
	viper.Set("users", []interface{}{map[string]interface{}{"password": "listsecret"}})
	viper.Set("apikey", "k")
	viper.Set("upstream.proxyurl", "http://u:pw@proxy")
	viper.Set("store.diskPath", "https://admin:pa%ss@nb.example:8081")

	got := Redacted()
	api := got["api"].(map[string]interface{})
	if api["authorization"] != "(set)" || api["port"] != 8081 {
		t.Errorf("api: %v", api)
	}
	if u := got["ctl"].(map[string]interface{})["url"]; u != "https://nb.example:8081/" {
		t.Errorf("ctl.url: %v", u)
	}
	if c := got["ctl"].(map[string]interface{})["authorization"]; c != "" {
		t.Errorf("unset ctl.authorization: %v", c)
	}
	all := fmt.Sprint(got)
	for _, s := range []string{"Bearer x", "hunter2", "listsecret", "apikey", "proxy", "pw", "pa%ss"} {
		if strings.Contains(all, s) {
			t.Errorf("%q shown: %s", s, all)
		}
	}
}
