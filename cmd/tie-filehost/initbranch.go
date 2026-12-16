package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// initBranchMain is `tie-filehost init-branch -store NAME PATH`: the one-off
// step that turns a directory (normally a freshly mounted disk) into a branch
// of a store. It writes PATH/.tie-branch and prints the [[BlobPaths.Branches]]
// entry to paste into the config. The server never does this itself, so an
// unmounted disk — an empty mount point — can never be mistaken for a new one.
//
// It refuses a directory that already carries an identity, and warns when the
// directory sits on the same filesystem as its parent (a mount point whose
// disk is not mounted). Exit status: 0 done, 1 refused, 2 usage.
func initBranchMain(args []string) int {
	fs := flag.NewFlagSet("init-branch", flag.ContinueOnError)
	store := fs.String("store", "", "name of the store the branch belongs to (as in [[BlobPaths]] Name)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: tie-filehost init-branch -store NAME PATH")
		fmt.Fprintln(fs.Output(), "\nWrites PATH/.tie-branch with a new ID and prints the config entry to add.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *store == "" || fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	root := filepath.Clean(fs.Arg(0))
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "tie-filehost init-branch: %s is not a directory\n", root)
		return 1
	}
	if sameDevice(root, filepath.Dir(root)) {
		fmt.Fprintf(os.Stderr, "tie-filehost init-branch: warning: %s is on the same filesystem as its parent; if it is a mount point, the disk is not mounted\n", root)
	}
	id, err := initBranch(root, *store, time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "tie-filehost init-branch: %v\n", err)
		return 1
	}
	fmt.Printf("# add to the [[BlobPaths]] entry named %q, then restart tie-filehost\n", *store)
	fmt.Println("  [[BlobPaths.Branches]]")
	fmt.Printf("  Path = %q\n", root)
	fmt.Printf("  ID   = %q\n", id)
	return 0
}
