//go:build linux || darwin || freebsd || netbsd || openbsd

package main

import "syscall"

// statfs reports the filesystem holding path: its size, and the bytes still
// available to an unprivileged writer (Bavail, not Bfree — the root reserve
// is not space the filehost can count on).
func statfs(path string) (diskSpace, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return diskSpace{}, err
	}
	bs := uint64(st.Bsize)
	return diskSpace{total: uint64(st.Blocks) * bs, free: uint64(st.Bavail) * bs, known: true}, nil
}

// sameDevice reports whether a and b are on the same filesystem.
func sameDevice(a, b string) bool {
	var sa, sb syscall.Stat_t
	if syscall.Stat(a, &sa) != nil || syscall.Stat(b, &sb) != nil {
		return false
	}
	return sa.Dev == sb.Dev
}
