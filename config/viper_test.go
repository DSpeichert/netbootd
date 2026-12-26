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
	t.Cleanup(func() { SearchPaths, ConfigFile, Unreadable, ReadErr = saved, savedCF, nil, nil; viper.Reset() })
	SearchPaths, ConfigFile, Unreadable, ReadErr = dirs, "", nil, nil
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

	initIn(t, a)
	if Unreadable == nil || ReadErr == nil || viper.GetString("ctl.url") != "" {
		t.Errorf("world-writable file read: Unreadable %v, ReadErr %v, ctl.url %q", Unreadable, ReadErr, viper.GetString("ctl.url"))
	}
	initIn(t, a, b)
	if Unreadable == nil || ReadErr != nil || viper.GetString("ctl.url") != "http://mine:1" {
		t.Errorf("want the next file: Unreadable %v, ReadErr %v, ctl.url %q", Unreadable, ReadErr, viper.GetString("ctl.url"))
	}
	// Group-writable is refused too.
	os.Chmod(path, 0o664)
	initIn(t, a)
	if Unreadable == nil || viper.GetString("ctl.url") != "" {
		t.Errorf("group-writable file read: Unreadable %v, ctl.url %q", Unreadable, viper.GetString("ctl.url"))
	}
}
