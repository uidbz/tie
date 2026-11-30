package tiedb

// Value interning: the trie of unique values (values are stored once,
// as a chain of per-level entries), the blob/hash level, and value lookup.

import (
	"bytes"
)

// insertHash stores raw under a fresh ID (or returns the existing ID when the
// value is already interned) and queues its TYPE_HASH record in disk mode. The
// caller holds changeMutex.
func (ic *Collection) insertHash(raw [32]byte) uint64 {
	if id, found := ic.hashValues.Get(raw); found {
		return id
	}
	id := ic.nextID()
	ic.hashEntries.Put(id, raw)
	ic.hashValues.Put(raw, id)
	if ic.writeToDisk {
		ic.queueWrite(FileMod{
			EntryType: TYPE_HASH,
			Mode:      FILE_ADD,
			EntryID:   id,
			HashValue: raw,
			Position:  ic.allocSlot(),
		})
	}
	return id
}

// loadHash reinserts a hash entry read from disk, keeping totalEntries in step
// with the highest seen ID (mirrors the TYPE_ENTRY load path).
func (ic *Collection) loadHash(entryID uint64, raw [32]byte) {
	ic.bumpTotalEntries(entryID)
	ic.hashEntries.Put(entryID, raw)
	ic.hashValues.Put(raw, entryID)
}

// asBlob returns the raw bytes for value when the blob policy matches it and the
// bytes fit the fixed 32-byte hash slot. A policy match whose encoding is not 32
// bytes falls through to the trie rather than corrupting the fixed frame.
func (ic *Collection) asBlob(value string) ([32]byte, bool) {
	if ic.blobPolicy == nil {
		return [32]byte{}, false
	}
	raw, ok := ic.blobPolicy.Encode(value)
	if !ok || len(raw) != 32 {
		return [32]byte{}, false
	}
	return [32]byte(raw), true
}

func (ic *Collection) secureLevelInIndex(level int) {
	ic.secureLevel.RLock()
	enough := level < ic.levelCount
	ic.secureLevel.RUnlock()
	if enough {
		return
	}

	ic.secureLevel.Lock()
	defer ic.secureLevel.Unlock()

	for i := ic.levelCount; i <= level; i++ {
		ic.levels = append(ic.levels, entryLevel{
			entries:             newLockedTree[uint64, *UniqueValue](uint64Hash),
			uniqueValues:        newLockedTree[UniqueValue, uint64](uniqueValueHash),
			associations:        newLockedTree[uint64, *AssociationSet](uint64Hash),
			reverseAssociations: newLockedTree[uint64, *AssociationSet](uint64Hash),
		})
		ic.levelCount++
	}
}

// levelAt returns the entryLevel at level under a read lock, guarding against a
// concurrent secureLevelInIndex append reallocating the levels slice. The
// second return is false when level is out of range.
func (ic *Collection) levelAt(level int) (entryLevel, bool) {
	ic.secureLevel.RLock()
	defer ic.secureLevel.RUnlock()
	if level < 0 || level >= ic.levelCount {
		return entryLevel{}, false
	}
	return ic.levels[level], true
}

// noteAssocLevel records that a forward association now lives at level. The
// association walks stop at that bound instead of walking every level the value
// trie has grown, which is what makes an association scan price the subject
// keys rather than the longest value in the collection (#180). Callers hold no
// lock: this is a CAS-max, so concurrent writers only pay the retry.
func (ic *Collection) noteAssocLevel(level int) {
	if level < 0 {
		return // HASH_LEVEL entries live in the hash trees, which are walked directly
	}
	want := int64(level + 1)
	for {
		cur := ic.assocLevelBound.Load()
		if want <= cur || ic.assocLevelBound.CompareAndSwap(cur, want) {
			return
		}
	}
}

// assocWalkLimit is how many trie levels a forward-association walk visits: one
// past the deepest level that has ever held one. Every level at or below it is
// still probed (a level whose associations were all deleted stays inside the
// bound), so the walk is a superset of the levels holding data — never a subset.
func (ic *Collection) assocWalkLimit() int {
	return int(ic.assocLevelBound.Load())
}

func (ic *Collection) valueExists(level int, parentId uint64, value [SIZE_VALUE]byte) (uint64, bool) {
	ic.secureLevelInIndex(level)

	lvl, ok := ic.levelAt(level)
	if !ok {
		return 0, false
	}
	if entryID, found := lvl.uniqueValues.Get(UniqueValue{parentId, value}); found {
		return entryID, true
	} else {
		return 0, false
	}
}

func (ic *Collection) insert(value string) (entryID uint64, level int) {
	ic.changeMutex.Lock()
	defer ic.changeMutex.Unlock()
	return ic.insertLocked(value)
}

// insertLocked interns value into the trie; the caller must hold changeMutex.
func (ic *Collection) insertLocked(value string) (entryID uint64, level int) {

	if raw, ok := ic.asBlob(value); ok {
		return ic.insertHash(raw), HASH_LEVEL
	}

	var lastParentID uint64
	bytes := []byte(value)
	checkExistance := true
	// Values are NUL-padded up to the fixed SIZE_VALUE frame. Note the format
	// quirk: when len(value) is an exact multiple of SIZE_VALUE the padding is
	// a FULL extra block, so such a value costs one extra trie level and record
	// (and a value that itself ends in a NUL is indistinguishable from padding
	// — see getValueString). This is on-disk format; changing it needs a
	// migration and a CHANGELOG entry, so it stays documented rather than fixed.
	align := make([]byte, SIZE_VALUE-len(bytes)%SIZE_VALUE)
	bytes = append(bytes, align...)

	var tmp uint64

	for i := 0; i < len(bytes); i = i + SIZE_VALUE {
		end := i + SIZE_VALUE
		level = i / SIZE_VALUE

		value := ([SIZE_VALUE]byte)(bytes[i:end])

		if checkExistance {
			tmp, checkExistance = ic.valueExists(level, lastParentID, value)
		}
		if checkExistance {
			lastParentID = tmp
		} else {
			checkExistance = false
			lastParentID = ic.insertValue(level, lastParentID, value)
		}
	}

	return lastParentID, level
}

func (ic *Collection) getEntryFromString(value string) (entryID uint64, level int, found bool) {
	if raw, ok := ic.asBlob(value); ok {
		if id, exists := ic.hashValues.Get(raw); exists {
			return id, HASH_LEVEL, true
		}
		return 0, 0, false
	}

	bytes := []byte(value)

	align := make([]byte, SIZE_VALUE-len(bytes)%SIZE_VALUE)
	bytes = append(bytes, align...)

	var lastParentId uint64
	var lastLevel int

	for i := 0; i < len(bytes); i = i + SIZE_VALUE {
		end := i + SIZE_VALUE
		level := i / SIZE_VALUE

		value := ([SIZE_VALUE]byte)(bytes[i:end])

		if tmp, exists := ic.valueExists(level, lastParentId, value); exists {
			lastParentId = tmp
			lastLevel = level
		} else {
			return 0, 0, false
		}
	}

	return lastParentId, lastLevel, true
}

func (ic *Collection) GetTotalEntries() uint64 {
	return ic.totalEntries.Load()
}

func (ic *Collection) nextID() uint64 {
	return ic.totalEntries.Add(1)
}

// bumpTotalEntries raises the id counter to at least id. The load pass runs
// concurrently over records in arbitrary order, so it CAS-maxes instead of
// taking a mutex: one counter, one synchronization scheme.
func (ic *Collection) bumpTotalEntries(id uint64) {
	for {
		cur := ic.totalEntries.Load()
		if id <= cur || ic.totalEntries.CompareAndSwap(cur, id) {
			return
		}
	}
}

func (ic *Collection) insertValue(level int, parentId uint64, value [SIZE_VALUE]byte) (entryID uint64) {
	entryID = ic.nextID()
	uv := &UniqueValue{parentId, value}

	if ic.writeToDisk {
		m := FileMod{
			EntryType:   TYPE_ENTRY,
			Mode:        FILE_ADD,
			Level:       level,
			EntryID:     entryID,
			UniqueValue: uv,
			Position:    ic.allocSlot(),
		}
		ic.queueWrite(m)
	}
	ic.insertEntry(level, entryID, uv)

	return entryID
}

func (ic *Collection) insertEntry(level int, id uint64, uv *UniqueValue) {
	ic.secureLevelInIndex(level)
	lvl, _ := ic.levelAt(level) // level exists after secureLevelInIndex
	lvl.entries.Put(id, uv)
	lvl.uniqueValues.Put(*uv, id)
}

func (ic *Collection) getUniqueValue(level int, id uint64) *UniqueValue {
	if lvl, ok := ic.levelAt(level); ok {
		if entry, found := lvl.entries.Get(id); found {
			return entry
		}
	}
	return nil
}

// Returns a copy of a full value. A missing entry at any level yields nil:
// CheckIndex deliberately samples dangling ids, and a nil-deref here would
// crash the very report that exists to surface them.
//
// The chain is collected and copied into ONE buffer: the old recursion
// re-appended at every level, which is O(L^2) bytes copied for an L-level
// value.
func (ic *Collection) getValue(level int, id uint64) []byte {
	if level < 0 {
		return []byte{}
	}
	chain := make([]*UniqueValue, 0, level+1)
	cur := id
	for l := level; l >= 0; l-- {
		uv := ic.getUniqueValue(l, cur)
		if uv == nil {
			return nil
		}
		chain = append(chain, uv)
		cur = uv.ParentId
	}
	out := make([]byte, 0, len(chain)*SIZE_VALUE)
	for i := len(chain) - 1; i >= 0; i-- {
		out = append(out, chain[i].Value[:]...)
	}
	return out
}

func (ic *Collection) getValueString(level int, entryID uint64) string {
	if level == HASH_LEVEL {
		if raw, found := ic.hashEntries.Get(entryID); found {
			return ic.blobPolicy.Decode(raw[:])
		}
		return ""
	}

	value := ic.getValue(level, entryID)
	// TrimRight only: values are NUL-padded to the fixed frame, so the
	// padding sits at the end. Trimming both ends (the old bytes.Trim) ate
	// leading NULs and a legitimate trailing NUL, so values were not
	// binary-safe. A value must not END in a NUL — that byte is padding.
	value = bytes.TrimRight(value, "\x00")

	return string(value)
}
