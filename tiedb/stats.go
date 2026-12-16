package tiedb

// Cheap, point-in-time statistics for an admin view (the triplestore's
// GET /-/admin/stats). Everything here is read from counters the engine
// already keeps, under the lock that already guards each one: no record-file
// I/O, no index walk, nothing that blocks a writer for longer than a slice
// length read. Numbers are therefore a snapshot, not a transaction.

import "sort"

// CollectionStats describes one loaded collection.
type CollectionStats struct {
	Namespace  string `json:"namespace"`
	Collection string `json:"collection"`
	// OnDisk is false for a memory-only collection.
	OnDisk   bool `json:"on_disk"`
	ReadOnly bool `json:"read_only"`
	// Entries is how many value IDs the collection has interned (values are
	// shared across triples, so this is not a triple count).
	Entries uint64 `json:"entries"`
	// FileBytes is the record file's logical size (disk mode).
	FileBytes int64 `json:"file_bytes"`
	// Records is the number of live fixed-width records in the file — interned
	// values and triples together — i.e. allocated slots minus freed ones
	// (disk mode).
	Records int64 `json:"records"`
	// Triples is the exact live triple count of a memory-only collection.
	Triples int64 `json:"triples"`
	// FreeSlots are freed records awaiting reuse: the file does not grow
	// while there are any.
	FreeSlots int `json:"free_slots"`
	// WriteQueue is how many writes are queued for the writer goroutine.
	WriteQueue int `json:"write_queue"`
	// TripleCache* describe the disk-mode LRU of decoded triples.
	TripleCacheEntries  int `json:"triple_cache_entries"`
	TripleCacheCapacity int `json:"triple_cache_capacity"`
	// SearchCache* describe the free-text search corpora (see search.go).
	SearchCacheBytes    int64 `json:"search_cache_bytes"`
	SearchCacheMaxBytes int64 `json:"search_cache_max_bytes"`
	SearchCorpora       int   `json:"search_corpora"`
	// Error is the sticky I/O failure that made the collection read-only,
	// if any (see Collection.Err).
	Error string `json:"error,omitempty"`
}

// CollectionStats returns statistics for every loaded collection, ordered by
// namespace and collection. Collections that exist on disk but have not been
// opened since the server started are not loaded and not listed.
func (tt *TieTree) CollectionStats() []CollectionStats {
	type loaded struct {
		key CollectionKey
		c   *Collection
	}
	// Collect first, measure after: ForEach holds a shard lock while it calls
	// back, and the measurements take other locks.
	var cols []loaded
	tt.collections.ForEach(func(k CollectionKey, c *Collection) {
		cols = append(cols, loaded{k, c})
	})
	out := make([]CollectionStats, 0, len(cols))
	for _, l := range cols {
		s := l.c.stats()
		s.Namespace, s.Collection = l.key.Database, l.key.Collection
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Collection < out[j].Collection
	})
	return out
}

func (ic *Collection) stats() CollectionStats {
	s := CollectionStats{
		OnDisk:     ic.writeToDisk,
		ReadOnly:   ic.readOnly,
		Entries:    ic.GetTotalEntries(),
		WriteQueue: len(ic.dBWriteQueue),
	}
	if err := ic.Err(); err != nil {
		s.Error = err.Error()
	}
	if ic.writeToDisk {
		ic.freespaceMutex.Lock()
		s.FileBytes = ic.db_size
		s.FreeSlots = len(ic.freespace)
		ic.freespaceMutex.Unlock()
		s.Records = s.FileBytes/ENTRY_SIZE - int64(s.FreeSlots)
	} else {
		ic.arenaMutex.Lock()
		s.Triples = int64(len(ic.arena) - len(ic.arenaFree))
		s.FreeSlots = len(ic.arenaFree)
		ic.arenaMutex.Unlock()
	}
	if ic.cache != nil {
		ic.cache.mu.Lock()
		s.TripleCacheEntries, s.TripleCacheCapacity = ic.cache.ll.Len(), ic.cache.capacity
		ic.cache.mu.Unlock()
	}
	ic.searchMu.Lock()
	s.SearchCacheBytes, s.SearchCacheMaxBytes, s.SearchCorpora = ic.searchBytes, ic.searchMaxBytes, len(ic.searchCache)
	ic.searchMu.Unlock()
	return s
}
