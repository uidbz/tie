package tiedb

// An association scan (QueryTags{HasRelation}, subjectsWithRelation,
// ForEachTriple) walks the per-level forward index. It used to walk every trie
// level, and the level count follows the LONGEST value in the collection: one
// oversized value made every scan pay for millions of empty levels (#180).
// These tests pin the fix — the walk is bounded by the levels that hold
// associations — and the benchmarks are the regression guard for the cost.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// longValue is 1 MB: 43,691 trie levels at SIZE_VALUE=24, which under the old
// walk cost roughly 12 ms per association scan on their own.
const longValue = 1 << 20

// assocFixture writes `subjects` short triples. With withLongValue it also
// stores one 1 MB value, which grows the level array ~43,000-fold without
// adding anything for the scan to find.
func assocFixture(t *testing.T, name string, subjects int, withLongValue bool) *Collection {
	t.Helper()
	dir := t.TempDir()
	db := NewDB(true)
	t.Cleanup(func() { db.Close() })
	col := db.GetCollection(CollectionKey{dir, name})
	for i := 0; i < subjects; i++ {
		key := fmt.Sprintf("subject-%06d", i)
		if err := col.Add(key, "status", "done"); err != nil {
			t.Fatal(err)
		}
		if err := col.Add(key, "name", fmt.Sprintf("item %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if withLongValue {
		if err := col.Add("subject-000000", "blob", strings.Repeat("x", longValue)); err != nil {
			t.Fatal(err)
		}
	}
	col.Sync()
	return col
}

// TestAssociationScanIgnoresLevelGrowth is the #180 regression test: adding one
// long value must not change what an association scan costs or returns.
func TestAssociationScanIgnoresLevelGrowth(t *testing.T) {
	const subjects = 200
	plain := assocFixture(t, "plain", subjects, false)
	long := assocFixture(t, "long", subjects, true)

	plainLevels, longLevels := plain.levelCount, long.levelCount
	if longLevels < plainLevels+10_000 {
		t.Fatalf("fixture did not grow the level array: plain=%d long=%d", plainLevels, longLevels)
	}
	t.Logf("levelCount: plain=%d long=%d", plainLevels, longLevels)

	// The walk bound follows the subject keys, not the longest value.
	if bound := long.assocWalkLimit(); bound > plainLevels+1 {
		t.Errorf("assocLevelBound = %d after a %d-byte value, want near the key depth (plain=%d)",
			bound, longValue, plainLevels)
	}

	// Same answers, at the same cost. Each fixture is scanned twice so the
	// measured pass is warm in both cases.
	scan := func(col *Collection) (int, time.Duration) {
		var d time.Duration
		for i := 0; i < 2; i++ {
			start := time.Now()
			sorted, total, ok := col.QueryTags(TagQuery{HasRelation: "status", Sort: SortOptions{Limit: -1}})
			d = time.Since(start)
			if !ok || total != subjects || len(sorted) != subjects {
				t.Fatalf("scan returned %d/%d (found=%v), want %d", len(sorted), total, ok, subjects)
			}
		}
		return subjects, d
	}
	_, plainDur := scan(plain)
	_, longDur := scan(long)
	t.Logf("QueryTags(HasRelation): plain=%v long=%v", plainDur.Round(time.Microsecond), longDur.Round(time.Microsecond))

	// The margin is deliberately wide: the old walk costs ~1000x more here, and
	// a CI machine under -race inflates both sides. The absolute floor keeps a
	// near-zero plain time from making the ratio noisy; the old walk still
	// clears it by ~6x.
	limit := 20 * plainDur
	if limit < 2*time.Millisecond {
		limit = 2 * time.Millisecond
	}
	if longDur > limit {
		t.Errorf("scan with a 1 MB value took %v, over the %v limit (plain fixture: %v) — the level walk regressed",
			longDur, limit, plainDur)
	}

	// A dump is bounded the same way and still complete.
	forEachCount := func(col *Collection) int {
		n := 0
		start := time.Now()
		col.ForEachTriple(func(StringTriple) { n++ })
		d := time.Since(start)
		t.Logf("ForEachTriple: %v triples=%d", d.Round(time.Microsecond), n)
		return n
	}
	if got, want := forEachCount(long), forEachCount(plain)+1; got != want {
		t.Errorf("ForEachTriple with long value = %d triples, want %d", got, want)
	}
}

// TestDeepKeyStillFound: the bound tracks key depth, so a subject key deep in
// the trie must still be enumerated.
func TestDeepKeyStillFound(t *testing.T) {
	db := NewDB(true)
	defer db.Close()
	col := db.GetCollection(CollectionKey{t.TempDir(), "deep"})

	deepKey := strings.Repeat("k", 20_000) // ~834 levels deep
	for _, key := range []string{"shallow", deepKey} {
		if err := col.Add(key, "status", "done"); err != nil {
			t.Fatal(err)
		}
	}
	if bound := col.assocWalkLimit(); bound < 800 {
		t.Fatalf("assocLevelBound = %d, want it to cover the deep key's level", bound)
	}
	set := col.subjectsWithRelation("status")
	if set.Size() != 2 {
		t.Fatalf("subjectsWithRelation(status) = %d, want 2", set.Size())
	}
	sorted, total, ok := col.QueryTags(TagQuery{HasRelation: "status", Sort: SortOptions{Limit: -1}})
	if !ok || total != 2 {
		t.Fatalf("QueryTags(HasRelation status) = %d (found=%v), want 2", total, ok)
	}
	found := map[string]bool{}
	for _, tr := range sorted {
		found[tr.Key] = true
	}
	if !found[deepKey] {
		t.Error("the deep subject key was dropped from the HasRelation scan")
	}
}

// TestBoundSurvivesDelete documents the bound as a superset: deleting every
// association leaves the bound in place, and the scan simply finds nothing.
func TestBoundSurvivesDelete(t *testing.T) {
	db := NewDB(true)
	defer db.Close()
	col := db.GetCollection(CollectionKey{t.TempDir(), "gone"})
	if err := col.Add("a", "status", "done"); err != nil {
		t.Fatal(err)
	}
	before := col.assocWalkLimit()
	if msg, ok := col.Delete("a", "status", "done"); !ok {
		t.Fatalf("delete failed: %s", msg)
	}
	if bound := col.assocWalkLimit(); bound != before {
		t.Errorf("assocLevelBound = %d after deleting the only association, want the monotone %d", bound, before)
	}
	if n := col.subjectsWithRelation("status").Size(); n != 0 {
		t.Errorf("subjectsWithRelation after delete = %d, want 0", n)
	}
}

// BenchmarkAssocScanLongValue is the #180 cost guard: the "long" column carries
// one extra 1 MB value and nothing else changes. Before the fix the long case
// ran ~1000x slower because the walk visited 43,691 extra empty levels.
func BenchmarkAssocScanLongValue(b *testing.B) {
	for _, long := range []bool{false, true} {
		name := "plain"
		if long {
			name = "with1MBValue"
		}
		db := NewDB(true)
		col := db.GetCollection(CollectionKey{b.TempDir(), name})
		for i := 0; i < 1000; i++ {
			key := fmt.Sprintf("subject-%06d", i)
			col.Add(key, "status", "done")
			col.Add(key, "name", fmt.Sprintf("item %d", i))
		}
		if long {
			col.Add("subject-000000", "blob", strings.Repeat("x", longValue))
		}
		col.Sync()
		b.Run(name, func(b *testing.B) {
			b.ReportMetric(float64(col.levelCount), "levels")
			for b.Loop() {
				if n := col.subjectsWithRelation("status").Size(); n != 1000 {
					b.Fatalf("got %d subjects, want 1000", n)
				}
			}
		})
		db.Close()
	}
}
