package tiedb

// Query paths: TagQuery/QueryTags, ExpandKeys and the plain Get lookup.

// Get returns the values of one relation for one subject — the value2 list of
// (key, value1), in no particular order. It used to return a TripleSet, a
// three-level nested map built for one lookup that could only be consumed by
// walking it back into a list (§8 S9).
//
// It answers only the forward triples (key, value1, *). It used to also merge in
// the reverse triples whose relation is value1, keyed by the other subject. That
// made Get unusable as a write primitive: for a self-referencing triple (the root
// directory's own "parent" edge) the merge overwrote the forward set, so
// SetValues/SimpleUpdate on the root's parent could delete the wrong values. It
// also resolved the entire reverse set for every call. Callers of Get read the
// forward set; anything wanting the other direction uses GetReverse.
func (ic *Collection) Get(key string, value1 string) ([]string, bool) {
	tree, found := ic.GetAssociations(key)
	if !found {
		return nil, false
	}
	triples, total := ic.Sort(tree, value1, SortOptions{Limit: -1})
	if total == 0 {
		return nil, false
	}
	values := make([]string, 0, len(triples))
	for _, t := range triples {
		values = append(values, t.Value2)
	}
	return values, true
}

// GetReverse returns the subjects that hold (subject, value1, key) — the "who
// references me" direction, as a list of subjects.
func (ic *Collection) GetReverse(key string, value1 string) ([]string, bool) {
	reverse, found := ic.GetReverseAssociations(key)
	if !found {
		return nil, false
	}
	triples, total := ic.Sort(reverse, value1, SortOptions{Limit: -1})
	if total == 0 {
		return nil, false
	}
	subjects := make([]string, 0, len(triples))
	for _, t := range triples {
		subjects = append(subjects, t.Key)
	}
	return subjects, true
}

// TagQuery selects entries by association membership: a match must be associated
// with the seed (Include[0]) and with every other Include value, and with none of
// the Exclude values. It expresses "things tagged with all of these but none of
// those" directly, so callers no longer compose raw set operations. Include and
// Exclude terms are matched by reverse association; Reverse also selects the seed
// via reverse associations (the tag-query case) rather than forward.
//
// Scope, when set, restricts matches to the associates of that value under a
// different relation than the Include/Exclude terms — e.g. scope a "tag" query to
// a "tie-type" so only audio files are returned. Because Scope's relation differs
// from the query terms' relation, it cannot be an Include term (intersect keys on
// the full {associate, relation} pair); it is applied by matching on associate
// identity alone. An empty Scope means no scoping.
type TagQuery struct {
	Include         []string    // AND across all; Include[0] is the seed set
	Exclude         []string    // NOT any of these
	Scope           string      // restrict to associates of this value, ignoring relation
	MissingRelation string      // keep only matches with NO triple under this relation
	HasRelation     string      // keep only matches carrying at least one triple under this relation
	Reverse         bool        // seed via reverse associations (tag query) vs forward
	Filter          string      // filter-in on value1 (relation)
	Sort            SortOptions // pagination (Offset/Limit/SortBy)
}

// resolveQuery applies the query's set algebra — the seed term, the AND of the
// remaining include terms, the exclusions, the scope, the missing-relation
// filter — and returns the association set the query matches. QueryTags and
// CoTags are the same algebra over different answers (§8 S6), so it lives here
// once: the two used to carry copies, and CoTags had already drifted (it never
// honoured MissingRelation).
//
// found=false means the seed term has no associations at all, so the query
// cannot match anything. empty=true means the seed existed but the algebra
// matched nothing (an unmet AND term, or a scope no subject carries).
func (ic *Collection) resolveQuery(q TagQuery) (set *AssociationSet, found, empty bool) {
	if len(q.Include) == 0 && q.HasRelation == "" {
		return nil, false, false
	}

	seeded := false
	if len(q.Include) > 0 {
		if q.Reverse {
			set, found = ic.GetReverseAssociations(q.Include[0])
		} else {
			set, found = ic.GetAssociations(q.Include[0])
		}
		if !found {
			return nil, false, false
		}
		seeded = true
	}

	if len(q.Include) > 1 {
		for _, tag := range q.Include[1:] {
			other, ok := ic.GetReverseAssociations(tag)
			if !ok {
				return nil, true, true // an unmet AND term yields no matches
			}
			set = set.intersect(other)
		}
	}

	for _, tag := range q.Exclude {
		if other, ok := ic.GetReverseAssociations(tag); ok {
			set = set.exclude(other)
		}
	}

	if q.Scope != "" {
		scope, ok := ic.GetReverseAssociations(q.Scope)
		if !ok {
			return nil, true, true // nothing carries the scope value
		}
		set = set.intersectByAssociate(scope)
	}

	// The presence half of the same pair MissingRelation expresses: "which
	// subjects hold this relation, whatever the value". Neither query direction
	// can answer it from a term, because both key on a value (#124). Without
	// Include it *is* the seed; with one it narrows the seed, matching on
	// subject identity the way Scope does.
	if q.HasRelation != "" {
		held := ic.subjectsWithRelation(q.HasRelation)
		if seeded {
			set = set.intersectByAssociate(held)
		} else {
			set = held
		}
	}

	if q.MissingRelation != "" {
		set = ic.filterMissingRelation(set, q.MissingRelation)
	}

	return set, true, false
}

// subjectsWithRelation returns one entry per subject carrying at least one
// forward triple under relation — the association list of the relation itself,
// which is what makes "which subjects hold relation R" answerable at all (#124).
//
// The walk is the same pass a dump makes (ForEachTriple), bounded to the levels
// that can hold a forward association, so this is a scan rather than an index
// hit: there is no value to key on, which is exactly the question the
// value-keyed indexes cannot answer. It is still the cheaper place to answer it
// — the alternative is shipping every triple to the caller.
//
// Entries are put in the shape a query seed needs (AssociateTo is the subject,
// Relation is the relation), so they intersect correctly with a term-seeded
// reverse set, and a subject holding several values under the relation appears
// once: use Expand (or Get) to see all of them.
func (ic *Collection) subjectsWithRelation(relation string) *AssociationSet {
	out := newAssociationSet()
	relID, _, found := ic.getEntryFromString(relation)
	if !found {
		return out // a relation that was never interned is carried by nothing
	}

	emit := func(tree *lockedTree[uint64, *AssociationSet]) {
		tree.ForEach(func(subjectID uint64, set *AssociationSet) {
			set.ForEach(func(ua UniqueAssociation, pos int64) {
				if ua.Relation != relID {
					return
				}
				// The tree's outer key is the subject's entry id, and entry ids
				// are unique per string, so this re-expresses the forward entry
				// in the reverse shape without resolving the record.
				out.Put(UniqueAssociation{AssociateTo: subjectID, Relation: relID}, pos)
			})
		})
	}

	// Same locking discipline as ForEachTriple: no collection lock is held across
	// the callback, because resolving a position re-enters the shard locks.
	//
	// The walk stops at the deepest level a forward association has ever been
	// stored at, not at levelCount: levelCount follows the longest value in the
	// collection, so one long value would otherwise price every association scan
	// (a 230 MB value made this loop visit 9.6 M levels, of which one held
	// anything, and cost 2.6 s to enumerate 1,395 triples — #180).
	for level, limit := 0, ic.assocWalkLimit(); level < limit; level++ {
		lvl, ok := ic.levelAt(level)
		if !ok {
			continue
		}
		emit(lvl.associations)
	}
	if ic.hashAssociations != nil {
		emit(ic.hashAssociations)
	}
	return out
}

// QueryTags resolves the include/exclude set algebra internally and returns the
// ordered, paginated matches with the pre-pagination total and whether the seed
// existed. The intermediate association trees never leave tiedb.
func (ic *Collection) QueryTags(q TagQuery) (sorted []StringTriple, total int, found bool) {
	set, found, empty := ic.resolveQuery(q)
	if !found {
		return nil, 0, false
	}
	if empty {
		return nil, 0, true
	}

	sorted, total = ic.GetPage(set, q.Filter, q.Sort)
	return sorted, total, true
}

// filterMissingRelation returns the subset of seed whose subject carries no
// forward triple under relation. It expresses "of these matches, keep the ones
// that lack a tag" without a full-collection scan or client-side download: each
// seed entry's subject is looked up in the forward index (a tiny per-subject
// set) and dropped if it has any association under the relation.
//
// This is the negation-of-existence the association algebra cannot express with
// Exclude (which removes a specific value, not the presence of a relation). Cost
// is O(len(seed)) forward point-lookups; memory is O(result), so it respects the
// engine's memory-over-speed weighting even on a metadata-heavy store.
func (ic *Collection) filterMissingRelation(seed *AssociationSet, relation string) *AssociationSet {
	relID, _, found := ic.getEntryFromString(relation)
	out := newAssociationSet()
	seed.ForEach(func(key UniqueAssociation, pos int64) {
		if !found {
			// The relation was never interned, so nothing carries it: every
			// seed entry qualifies as "missing" it.
			out.Put(key, pos)
			return
		}
		// The reverse-set entry carries the subject id but not its level; the
		// stored triple does, so resolve it to reach the subject's forward set.
		t, ok := ic.resolveEntry(key, pos)
		if !ok {
			return
		}
		if !ic.getAssociations(t.Level, t.Key).HasRelation(relID) {
			out.Put(key, pos)
		}
	})
	return out
}

// ExpandKeys returns one Row per key holding that key's forward attributes
// (relation -> values), reusing the same GetAssociations + Sort path a query
// uses. Keys with no associations are skipped. Order follows the input keys.
// This is the multi-key batch fetch that lets a client attach metadata to many
// matches (or list many entries) in one round trip instead of one Get per key.
func (ic *Collection) ExpandKeys(keys []string, filter string) []Row {
	rows := make([]Row, 0, len(keys))
	for _, key := range keys {
		tree, found := ic.GetAssociations(key)
		if !found {
			continue
		}
		sorted, _ := ic.Sort(tree, filter, SortOptions{Limit: -1})
		if len(sorted) == 0 && filter == "" {
			// The set outlives its last triple (outer keys are never removed),
			// so a fully-deleted subject would otherwise expand to an empty
			// row and look like it still exists.
			continue
		}
		attrs := make(map[string][]string)
		for _, t := range sorted {
			attrs[t.Value1] = append(attrs[t.Value1], t.Value2)
		}
		rows = append(rows, Row{Key: key, Attributes: attrs})
	}
	return rows
}
