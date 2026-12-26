package config

import (
	"net/url"
	"strings"

	"github.com/spf13/viper"
)

// shownKeys are the configuration keys netbootd reads, which Redacted shows;
// anything else in netbootd.yml is not used, and not shown either.
var shownKeys = []string{
	"address", "interface", "rootPath", "manifestPath",
	"api.port", "api.TLSCertificatePath", "api.TLSPrivateKeyPath", "api.authorization",
	"http.port", "syslog.port",
	"store.backend", "store.diskPath", "store.sqlitePath",
	"events.limit", "discovery.limit",
	"ctl.url", "ctl.authorization",
	"debug", "trace", "no-color", "disable-journal-logger", "enable-json-logger",
}

// secretKeys are shown as "(set)" if set, else "".
var secretKeys = map[string]bool{"api.authorization": true, "ctl.authorization": true}

// Redacted is the configuration netbootd uses (config file, flags,
// environment, defaults; keys in lower case, nested by their dots), for
// showing to API clients: only the keys it reads, with secrets (the
// Authorization values) replaced by "(set)", and the user information
// (credentials) of URLs left out. The file it was read from is "configFile".
func Redacted() map[string]interface{} {
	out := map[string]interface{}{}
	if f := viper.ConfigFileUsed(); f != "" {
		out["configFile"] = f
	}
	for _, k := range shownKeys {
		var v interface{} = viper.Get(k)
		switch {
		case secretKeys[k]:
			if viper.GetString(k) != "" {
				v = "(set)"
			} else {
				v = ""
			}
		case v == nil:
			continue
		default:
			if s, ok := v.(string); ok {
				v = withoutUserinfo(s)
			}
		}
		put(out, strings.Split(strings.ToLower(k), "."), v)
	}
	return out
}

func put(m map[string]interface{}, path []string, v interface{}) {
	for _, p := range path[:len(path)-1] {
		sub, ok := m[p].(map[string]interface{})
		if !ok {
			sub = map[string]interface{}{}
			m[p] = sub
		}
		m = sub
	}
	m[path[len(path)-1]] = v
}

// withoutUserinfo drops the user and password from a URL; other strings are
// returned as they are. A string that looks like a URL with user information
// but does not parse is replaced.
func withoutUserinfo(s string) string {
	if !strings.Contains(s, "@") || !strings.Contains(s, "://") {
		return s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "(unparseable URL)"
	}
	if u.User == nil {
		return s
	}
	u.User = nil
	return u.String()
}
