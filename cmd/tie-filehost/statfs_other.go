//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package main

// statfs has no portable implementation here. Space is reported as unknown:
// placement treats every writable branch as having room (MinFreeSpace cannot
// be enforced) and pfrd weighs them equally.
func statfs(path string) (diskSpace, error) {
	return diskSpace{}, nil
}

// sameDevice cannot tell here; it never warns.
func sameDevice(a, b string) bool { return false }
