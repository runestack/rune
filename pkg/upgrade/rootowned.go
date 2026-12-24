package upgrade

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// checkRootOwned refuses a path that anyone but root could change or replace:
// it and every directory above it must be root's, not writable by group or
// others, and not a symlink.
func checkRootOwned(path string) error {
	rel, err := filepath.Rel(trustedBase, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("%s is not an absolute path", path)
	}
	p := trustedBase
	for _, part := range append([]string{""}, strings.Split(rel, "/")...) {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink; `rune upgrade` needs the real path", p)
		case !ok || st.Uid != trustedUID || fi.Mode().Perm()&0o022 != 0:
			return fmt.Errorf("%s must belong to root and be writable by root only; to fix it, run as root:  chown root:root %s && chmod go-w %s", p, p, p)
		}
	}
	return nil
}
