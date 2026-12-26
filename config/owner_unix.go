//go:build unix

package config

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// checkOwner refuses a config file that someone other than this user (or
// root) owns or that others may write. Group write is allowed only for this
// user's own primary group (umask 002 with a group per user is common).
func checkOwner(path string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if st.Uid != uint32(os.Geteuid()) && st.Uid != 0 {
		return fmt.Errorf("%s: owned by uid %d, not this user or root: ignored", path, st.Uid)
	}
	perm := fi.Mode().Perm()
	if perm&0o002 != 0 || (perm&0o020 != 0 && st.Gid != uint32(os.Getegid())) {
		return fmt.Errorf("%s: writable by others (mode %04o): ignored", path, perm)
	}
	return nil
}
