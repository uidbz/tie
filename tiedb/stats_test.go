package tiedb

import "testing"

// TestCollectionStatsCountsWhatIsLoaded: stats list exactly the loaded
// collections, in order, with live counts that follow adds and deletes, in
// both storage modes.
func TestCollectionStatsCountsWhatIsLoaded(t *testing.T) {
	for _, disk := range []bool{true, false} {
		db := NewDB(disk)
		dir := t.TempDir()
		b := db.GetCollection(CollectionKey{dir, "b"})
		a := db.GetCollection(CollectionKey{dir, "a"})
		for _, v := range []string{"x", "y", "z"} {
			if err := a.Add("k", "rel", v); err != nil {
				t.Fatal(err)
			}
		}
		b.Add("k", "rel", "v")
		a.Delete("k", "rel", "z")
		a.Sync()
		b.Sync()

		st := db.CollectionStats()
		if len(st) != 2 || st[0].Collection != "a" || st[1].Collection != "b" || st[0].Namespace != dir {
			t.Fatalf("disk=%v: stats = %+v, want a then b", disk, st)
		}
		s := st[0]
		if s.OnDisk != disk || s.Entries == 0 || s.Error != "" {
			t.Errorf("disk=%v: stats for a = %+v", disk, s)
		}
		if disk {
			if s.FileBytes == 0 || s.Records <= 0 || s.FreeSlots == 0 {
				t.Errorf("disk mode: file %d records %d free %d; want a file, live records and the deleted slot free", s.FileBytes, s.Records, s.FreeSlots)
			}
		} else if s.Triples != 2 {
			t.Errorf("memory mode: triples = %d, want 2 (3 added, 1 deleted)", s.Triples)
		}
		db.Close()
	}
}
