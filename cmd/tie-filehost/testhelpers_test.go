package main

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/uidbz/tie/metadata"
)

// hashBytes is the content address the filehost gives data.
func hashBytes(data []byte) (string, error) { return metadata.HashReader(bytes.NewReader(data)) }

// testStore builds a bare one-branch store rooted at dir — the shape most
// tests drive directly, without going through initStores.
func testStore(dir string) *blobStore {
	di, _, _ := loadDirIndex(dir)
	return &blobStore{branches: []*branch{{path: dir, online: true, dirs: di}}}
}

// primaryPath is the first branch's root: the whole store, for a
// single-directory store.
func (st *blobStore) primaryPath() string { return st.branches[0].path }

// makeDestinationPath returns where hash lives on the store's first branch,
// creating the shard directories, so a test can plant a blob by hand.
func (st *blobStore) makeDestinationPath(hash string) (string, error) {
	dest, err := PathFromHash(st.primaryPath(), hash)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return "", err
	}
	return dest, nil
}
