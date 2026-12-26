//go:build unix

package config

import (
	"io/fs"
	"os"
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
	me := uint32(os.Geteuid())
	other := me + 4242
	if other == 0 {
		other++
	}
	for _, tc := range []struct {
		uid  uint32
		mode fs.FileMode
		ok   bool
	}{
		{me, 0o600, true},
		{me, 0o644, true},
		{0, 0o644, true},
		{other, 0o644, false},
		{me, 0o664, false},
		{me, 0o646, false},
		{0, 0o666, false},
	} {
		err := checkOwner("netbootd.yml", fakeInfo{mode: tc.mode, st: syscall.Stat_t{Uid: tc.uid}})
		if (err == nil) != tc.ok {
			t.Errorf("uid %d mode %04o: err %v, want ok=%v", tc.uid, tc.mode, err, tc.ok)
		}
	}
}
