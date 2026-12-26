package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
)

func TestConfigSearch(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	// Files viper's search would take: the binary, other formats, a directory.
	for _, name := range []string{"netbootd", "netbootd.toml", "netbootd.json"} {
		os.WriteFile(filepath.Join(a, name), []byte("\x7fELF"), 0o755)
	}
	os.Mkdir(filepath.Join(a, "netbootd.yml"), 0o755)
	initIn(t, a)
	if ReadErr == nil || Unreadable != nil || viper.ConfigFileUsed() != "" {
		t.Errorf("read something: ReadErr %v, Unreadable %v, %q", ReadErr, Unreadable, viper.ConfigFileUsed())
	}
	os.WriteFile(filepath.Join(b, "netbootd.yaml"), []byte("ctl:\n  url: http://yaml:1\n"), 0o644)
	os.WriteFile(filepath.Join(b, "netbootd.yml"), []byte("ctl:\n  url: http://yml:1\n"), 0o644)
	initIn(t, a, b)
	if viper.GetString("ctl.url") != "http://yml:1" || ReadErr != nil {
		t.Errorf("want the .yml first: %q %v", viper.GetString("ctl.url"), ReadErr)
	}
}

// initIn runs InitConfig searching dirs, and restores the globals after.
func initIn(t *testing.T, dirs ...string) {
	t.Helper()
	saved, savedCF := SearchPaths, ConfigFile
	t.Cleanup(func() {
		SearchPaths, ConfigFile, Unreadable, IgnoredErr, ReadErr, Strict = saved, savedCF, nil, nil, nil, false
		viper.Reset()
	})
	SearchPaths, ConfigFile, Unreadable, IgnoredErr, ReadErr = dirs, "", nil, nil, nil
	viper.Reset()
	InitConfig()
}

func TestInitConfigUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	a, b := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(a, "netbootd.yml"), []byte("api: {}\n"), 0)

	initIn(t, a)
	if Unreadable == nil || ReadErr == nil {
		t.Errorf("only an unreadable file: Unreadable %v, ReadErr %v", Unreadable, ReadErr)
	}

	// A readable one later is read; the unreadable one is still reported (the
	// server stops on it).
	os.WriteFile(filepath.Join(b, "netbootd.yml"), []byte("ctl:\n  url: http://x:1\n"), 0o644)
	initIn(t, a, b)
	if Unreadable == nil || ReadErr != nil || viper.GetString("ctl.url") != "http://x:1" {
		t.Errorf("later file: Unreadable %v, ReadErr %v, ctl.url %q", Unreadable, ReadErr, viper.GetString("ctl.url"))
	}

	// A directory this user may not search is not "no config"; after the
	// file read, it is not looked at.
	c := t.TempDir()
	os.WriteFile(filepath.Join(c, "netbootd.yml"), []byte("api: {}\n"), 0o644)
	os.Chmod(c, 0)
	defer os.Chmod(c, 0o700)
	initIn(t, c)
	if Unreadable == nil {
		t.Errorf("unsearchable directory: Unreadable %v, ReadErr %v", Unreadable, ReadErr)
	}
	initIn(t, b, c)
	if Unreadable != nil || ReadErr != nil {
		t.Errorf("unsearchable directory after the file read: Unreadable %v, ReadErr %v", Unreadable, ReadErr)
	}
}

func TestInitConfigWritableByOthers(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	path := filepath.Join(a, "netbootd.yml")
	os.WriteFile(path, []byte("ctl:\n  url: http://attacker:1\n"), 0o644)
	os.Chmod(path, 0o666) // past the umask
	os.WriteFile(filepath.Join(b, "netbootd.yml"), []byte("ctl:\n  url: http://mine:1\n"), 0o600)

	Strict = true
	initIn(t, a)
	if IgnoredErr == nil || ReadErr == nil || viper.GetString("ctl.url") != "" || viper.ConfigFileUsed() != "" {
		t.Errorf("world-writable file read: IgnoredErr %v, ReadErr %v, ctl.url %q, used %q", IgnoredErr, ReadErr, viper.GetString("ctl.url"), viper.ConfigFileUsed())
	}
	Strict = true
	initIn(t, a, b)
	if IgnoredErr == nil || ReadErr != nil || viper.GetString("ctl.url") != "http://mine:1" || viper.ConfigFileUsed() != filepath.Join(b, "netbootd.yml") {
		t.Errorf("want the next file: IgnoredErr %v, ReadErr %v, ctl.url %q, used %q", IgnoredErr, ReadErr, viper.GetString("ctl.url"), viper.ConfigFileUsed())
	}

	// A symlink is judged by the file it reaches: to the world-writable
	// one, refused; to this user's own, read.
	c := t.TempDir()
	link := filepath.Join(c, "netbootd.yml")
	os.Symlink(path, link)
	Strict = true
	initIn(t, c)
	if IgnoredErr == nil || viper.GetString("ctl.url") != "" {
		t.Errorf("symlink to a world-writable file read: IgnoredErr %v, ctl.url %q", IgnoredErr, viper.GetString("ctl.url"))
	}
	os.Remove(link)
	os.Symlink(filepath.Join(b, "netbootd.yml"), link)
	Strict = true
	initIn(t, c)
	if IgnoredErr != nil || viper.GetString("ctl.url") != "http://mine:1" {
		t.Errorf("symlink to own file: IgnoredErr %v, ctl.url %q", IgnoredErr, viper.GetString("ctl.url"))
	}

	// The server is not strict: it reads the file as before.
	Strict = false
	initIn(t, a)
	if IgnoredErr != nil || Unreadable != nil || ReadErr != nil || viper.GetString("ctl.url") != "http://attacker:1" {
		t.Errorf("server: IgnoredErr %v, Unreadable %v, ReadErr %v, ctl.url %q", IgnoredErr, Unreadable, ReadErr, viper.GetString("ctl.url"))
	}
}

// An unreadable file (the server's) before an ignored one: both are kept, so
// the ignored one can still be reported.
func TestInitConfigUnreadableThenIgnored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(a, "netbootd.yml"), []byte("api: {}\n"), 0)
	planted := filepath.Join(b, "netbootd.yml")
	os.WriteFile(planted, []byte("ctl:\n  url: http://planted:1\n"), 0o644)
	os.Chmod(planted, 0o666)
	os.WriteFile(filepath.Join(c, "netbootd.yml"), []byte("ctl:\n  url: http://mine:1\n"), 0o600)
	Strict = true
	initIn(t, a, b, c)
	if Unreadable == nil || IgnoredErr == nil || ReadErr != nil || viper.GetString("ctl.url") != "http://mine:1" {
		t.Errorf("Unreadable %v, IgnoredErr %v, ReadErr %v, ctl.url %q", Unreadable, IgnoredErr, ReadErr, viper.GetString("ctl.url"))
	}
}
