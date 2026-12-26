//go:build unix

package config

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/spf13/viper"
	"time"
)

type fakeInfo struct {
	mode fs.FileMode
	st   syscall.Stat_t
}

func (f fakeInfo) Name() string       { return "netbootd.yml" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any           { return &f.st }

func TestCheckOwner(t *testing.T) {
	me, gid := uint32(os.Geteuid()), uint32(os.Getegid())
	other := me + 4242
	if other == 0 {
		other++
	}
	for _, tc := range []struct {
		uid, gid uint32
		mode     fs.FileMode
		ok       bool
	}{
		{me, gid, 0o600, true},
		{me, gid, 0o644, true},
		{0, 0, 0o644, true},
		{other, gid, 0o644, false},
		{me, gid, 0o664, true}, // this user's own group (umask 002)
		{me, gid + 1, 0o664, false},
		{me, gid, 0o646, false},
		{0, 0, 0o666, false},
	} {
		err := checkOwner("netbootd.yml", fakeInfo{mode: tc.mode, st: syscall.Stat_t{Uid: tc.uid, Gid: tc.gid}})
		if (err == nil) != tc.ok {
			t.Errorf("uid %d gid %d mode %04o: err %v, want ok=%v", tc.uid, tc.gid, tc.mode, err, tc.ok)
		}
	}
}

// A FIFO swapped in for netbootd.yml after the search's Stat neither blocks
// readChecked nor stops the client: it is ignored like a foreign file.
func TestReadCheckedFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "netbootd.yml")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() { done <- readChecked(path) }()
	select {
	case err := <-done:
		if !errors.Is(err, errNotOwned) {
			t.Fatalf("FIFO: %v, want it ignored", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readChecked blocked on a FIFO")
	}
}

// A socket in netbootd.yml's place (open fails with ENXIO) is ignored, not fatal.
func TestReadCheckedSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "netbootd.yml")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	if err := readChecked(path); !errors.Is(err, errNotOwned) {
		t.Fatalf("socket: %v, want it ignored", err)
	}
	if err := readChecked(filepath.Join(t.TempDir(), "gone.yml")); !errors.Is(err, errNotOwned) {
		t.Fatalf("missing file: %v, want it ignored", err)
	}
}

// netbootd.yml in a working directory whose absolute path this user cannot
// walk (a parent not searchable) is still read: it is opened as found.
func TestReadCheckedUnreachableCwd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root walks any directory")
	}
	a := filepath.Join(t.TempDir(), "a")
	b := filepath.Join(a, "b")
	os.MkdirAll(b, 0o755)
	os.WriteFile(filepath.Join(b, "netbootd.yml"), []byte("ctl:\n  url: http://cwd:1\n"), 0o600)
	t.Chdir(b)
	os.Chmod(a, 0)
	defer os.Chmod(a, 0o755)
	viper.Reset()
	defer viper.Reset()
	if err := readChecked("netbootd.yml"); err != nil || viper.GetString("ctl.url") != "http://cwd:1" {
		t.Fatalf("readChecked: %v, ctl.url %q", err, viper.GetString("ctl.url"))
	}
}
