//go:build unix

package serve

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// chmodPrivateDir makes a directory readable only by its owner.
func chmodPrivateDir(dir string) error { return os.Chmod(dir, 0o700) }

// trustedDir reports why a directory may not be trusted as a default root:
// it must belong to this user and not be writable by group or others.
func trustedDir(st os.FileInfo) error {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("its owner cannot be read")
	}
	if int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("it belongs to another user (uid %d)", sys.Uid)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("others can write to it (mode %04o)", st.Mode().Perm())
	}
	return nil
}

// trustedAncestors checks every folder above dir (a path with symlinks
// resolved) up to the root, the way ssh checks the folders above
// ~/.ssh: whoever can rename entries in an ancestor can swap the folder
// for one of their own. Each must belong to root or this user, and must
// not be writable by group or others unless its sticky bit is set (as on
// /tmp, where others cannot rename what they do not own).
func trustedAncestors(dir string) error {
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		st, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("the folder above it, %s, cannot be checked: %v", p, err)
		}
		if err := trustedAncestor(st); err != nil {
			return fmt.Errorf("the folder above it, %s, %v", p, err)
		}
		if parent := filepath.Dir(p); parent == p {
			return nil
		}
	}
}

// trustedAncestor reports why one ancestor folder may not be trusted.
func trustedAncestor(st os.FileInfo) error {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("has an owner that cannot be read")
	}
	if sys.Uid != 0 && int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("belongs to another user (uid %d)", sys.Uid)
	}
	if st.Mode().Perm()&0o022 != 0 && st.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("can be written by others without the sticky bit (mode %04o)", st.Mode().Perm())
	}
	return nil
}
