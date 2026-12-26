//go:build unix

package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
