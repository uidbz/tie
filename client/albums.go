package client

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/uidbz/tie/io/archivelib"
	"github.com/uidbz/tie/io/putlib"
	"github.com/uidbz/tie/metadata"
	"github.com/uidbz/tie/metadata/tag"
)

// GroupMode selects how PlanAlbumImport clusters audio files into albums.
type GroupMode int

const (
	// GroupAuto groups by directory, then splits directories whose files carry
	// conflicting album tags and merges groups whose tags prove they are the
	// same album (multi-disc sets, scattered rips).
	GroupAuto GroupMode = iota
	// GroupDir groups strictly by directory: each directory containing audio
	// files directly is one album, imported as a faithful tree mirror.
	GroupDir
	// GroupTags ignores the directory layout and clusters by album tags;
	// untagged files fall back to per-directory groups.
	GroupTags
)

// ParseGroupMode converts a CLI flag value ("auto"|"dir"|"tags") to a
// GroupMode; the empty string selects the default (auto).
func ParseGroupMode(s string) (GroupMode, error) {
	switch s {
	case "", "auto":
		return GroupAuto, nil
	case "dir":
		return GroupDir, nil
	case "tags":
		return GroupTags, nil
	}
	return GroupAuto, fmt.Errorf("unknown grouping mode %q (want auto, dir or tags)", s)
}

// AlbumGroup is one album discovered by PlanAlbumImport: the source files, the
// rendered import destination, and human-reviewable warnings.
type AlbumGroup struct {
	// SourceDir is the group's on-disk root: the directory itself for a dir
	// group, the common prefix of the member files for a merged/tag group,
	// the containing directory for an archive group.
	SourceDir string
	// Files, when non-nil, is the explicit audio file list to import (merged,
	// split and tag groups, and disc-structured dir groups after conversion).
	// Nil means the whole SourceDir tree is imported verbatim (dir groups),
	// sidecars and subdirectories included.
	Files []string
	// Sidecars lists non-audio member files to import alongside Files
	// (cover art, booklets, logs). A dir group converted to an explicit import
	// by its disc structure collects them all; merged/split/tag groups carry
	// their best cover image (addGroupCoverSidecar).
	Sidecars []string
	// SubPaths maps a member source path (Files and Sidecars) to its
	// slash-separated destination path below Dest, e.g. "cd2/01.flac". It is
	// the planner's disc-aware placement: multi-disc groups route each member
	// to its cd<N> subdirectory, single-disc groups drop disc-like directory
	// levels. Nil (or a missing key) means legacy placement — the file's
	// path below SourceDir, preserved verbatim.
	SubPaths map[string]string
	// IsArchive marks a single-file group: an archive blob of audio members.
	// It imports as one file into Dest and gets no dir-type stamp — the blob
	// itself carries the audio-archive classification.
	IsArchive bool
	// ArchiveCover names the best cover image member inside an archive group,
	// chosen during the scan. ImportAlbums extracts it and records the
	// archive blob's cover relation; it is empty when no image was found.
	ArchiveCover string
	// Dest is the virtual import root without a scheme (e.g.
	// "/music/Miles Davis/1959. Kind of Blue"), rendered from the dir-type's
	// ImportDest template, or the on-disk source path when no template
	// applies. Empty when nothing could be rendered; the group is skipped.
	Dest   string
	Artist string // aggregated: AlbumArtist, falling back to Artist
	Album  string
	Year   int
	Tracks int   // audio file count (1 for archive groups)
	Size   int64 // total member bytes
	// Warnings lists review notes: missing tags, mixed artists without an
	// album-artist tag, destination collisions with other groups.
	Warnings []string

	metas []metadata.Media // member audio metadata, for aggregation
	// audioPaths holds the member audio file paths, parallel to metas. For
	// file-list groups it duplicates Files; for dir groups it is the tree's
	// audio content, retained so a disc-structured dir group can convert to
	// an explicit import without rescanning.
	audioPaths []string
}

// WholeTree reports whether the group imports its SourceDir as a faithful
// tree mirror via ImportDir (sidecars included), rather than an explicit
// audio file list. A dir group with a disc structure converts to an explicit
// import during planning (Files/Sidecars/SubPaths populated), so it reports
// false even though its content is the whole tree.
func (g AlbumGroup) WholeTree() bool { return g.Files == nil && !g.IsArchive }

// AlbumPlanOptions configures PlanAlbumImport.
type AlbumPlanOptions struct {
	DirType string // ImportDest lookup key, e.g. "audio-dir"
	// Template overrides Config.ImportDest[DirType] when non-empty (the CLI's
	// --dest doubles as an inline template in album mode).
	Template string
	Mode     GroupMode
	// ScanProgress, when non-nil, is called during the library scan with the
	// probed and total file counts (at most once per 1000 files, plus a final
	// call). Libraries on slow or network filesystems take a while to probe.
	ScanProgress func(scanned, total int)
}

// scannedFile is one probed library file: classification, size and (for audio)
// extracted tags.
type scannedFile struct {
	path      string
	size      int64
	isArchive bool // audio archive blob (tie-type audio-archive)
	meta      metadata.Media
	// coverMember is the best cover image inside a zip archive, chosen while
	// the planner already lists its members. Empty for plain files and
	// archives without a recognized image.
	coverMember string
}

// PlanAlbumImport scans root for albums and returns the import plan without
// touching the network: which groups import where, with what counts and
// warnings. dirType selects the destination template (Config.ImportDest),
// overridden by opts.Template. Grouping follows opts.Mode (see GroupMode).
//
// An archive of audio members becomes a one-file group (imported as an
// audio-archive blob). A directory whose files carry conflicting album tags
// is split (auto mode), and directories sharing one album identity are merged
// (auto/tags mode); split and merged groups import their audio files plus the
// best cover image found for the album.
// A whole-tree group nested around another group double-parents the nested
// files (legitimate, but flagged in Warnings).
func PlanAlbumImport(cfg Config, root string, opts AlbumPlanOptions) ([]AlbumGroup, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	audio, tree, err := scanAudioFiles(root, opts.ScanProgress)
	if err != nil {
		return nil, err
	}
	groups := groupAlbums(audio, opts.Mode)

	tmpl := opts.Template
	if tmpl == "" {
		tmpl = cfg.ImportDest[opts.DirType]
	}
	finalizePlan(groups, tmpl, tree)
	return groups, nil
}

// finalizePlan renders every group's destination, fills display fields, adds
// collision/nesting warnings, computes disc-aware placement, and sorts the
// plan by destination.
func finalizePlan(groups []AlbumGroup, tmpl string, tree []pathSize) {
	for i := range groups {
		finalizeAlbumGroup(&groups[i], tmpl)
	}
	warnDestCollisions(groups)
	warnNestedGroups(groups)
	// Disc placement runs after the nesting analysis: a converted dir group
	// no longer reads as WholeTree, but it still covers its whole tree, so
	// nested groups remain double-parented and must keep their warning.
	for i := range groups {
		placeAlbumDiscs(&groups[i], tree)
	}
	// Explicit file-list groups (merged multi-disc sets, split/tag clusters)
	// import audio only; give each one its best cover image as a sidecar so
	// the artwork is not left behind. Whole-tree groups already import every
	// sidecar verbatim.
	audioDirs := audioDirSet(groups)
	for i := range groups {
		addGroupCoverSidecar(&groups[i], tree, audioDirs)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Dest != groups[j].Dest {
			return groups[i].Dest < groups[j].Dest
		}
		return groups[i].SourceDir < groups[j].SourceDir
	})
}

// pathSize is one file found by the library walk: its path and byte size.
type pathSize struct {
	path string
	size int64
}

// scanAudioFiles walks root and classifies every file, keeping audio files
// (with their extracted tags) and audio-archive blobs. The full walk list is
// returned alongside so a disc-structured dir group can later collect its
// sidecar files without a second walk. Classification runs on a wide worker
// pool: it is I/O-bound, and libraries may live on high-latency (network)
// filesystems where many in-flight opens are what buys throughput.
// progress, when non-nil, receives (probed, total) updates.
func scanAudioFiles(root string, progress func(scanned, total int)) ([]scannedFile, []pathSize, error) {
	var paths []pathSize
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		paths = append(paths, pathSize{p, info.Size()})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	workers := runtime.NumCPU() * 8
	if workers > 64 {
		workers = 64
	}
	if workers < 8 {
		workers = 8
	}
	jobs := make(chan pathSize)
	var mu sync.Mutex
	var out []scannedFile
	probed := 0
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				t, meta, coverMember, err := probeMediaFile(j.path)
				mu.Lock()
				probed++
				if progress != nil && probed%1000 == 0 {
					progress(probed, len(paths))
				}
				mu.Unlock()
				if err != nil {
					continue // unreadable files simply don't group
				}
				sf := scannedFile{path: j.path, size: j.size, coverMember: coverMember}
				switch t {
				case TieAudioFile:
					sf.meta = meta
				case TieAudioArchive:
					sf.isArchive = true
				default:
					continue
				}
				mu.Lock()
				out = append(out, sf)
				mu.Unlock()
			}
		}()
	}
	for _, j := range paths {
		jobs <- j
	}
	close(jobs)
	wg.Wait()
	if progress != nil {
		progress(len(paths), len(paths))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, paths, nil
}

// probeMediaFile classifies path and, for audio files, extracts embedded tags
// — all over a single open of the file (an important saving on network
// filesystems). The tie-type, metadata (empty for non-audio), and any open or
// read error are returned; a tag parse failure on an audio file degrades to
// empty metadata rather than an error.
func probeMediaFile(path string) (TieType, metadata.Media, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return TieUnknownFile, metadata.Media{}, "", err
	}
	defer f.Close()

	t, err := GetTieType(f)
	if err != nil {
		return TieUnknownFile, metadata.Media{}, "", err
	}
	switch t {
	case TieAudioFile:
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return t, metadata.Media{}, "", nil
		}
		m, err := tag.ReadFrom(f)
		if err != nil {
			return t, metadata.Media{}, "", nil
		}
		track, _ := m.Track()
		disc, discTotal := m.Disc()
		return t, metadata.Media{
			Title:       m.Title(),
			Artist:      m.Artist(),
			AlbumArtist: m.AlbumArtist(),
			Album:       m.Album(),
			Year:        m.Year(),
			Track:       track,
			Disc:        disc,
			DiscTotal:   discTotal,
			Duration:    m.Duration().Seconds(),
		}, "", nil
	case TieArchiveFile:
		// The fd is a seekable ReaderAt: peek at the members to refine the
		// classification (audio-archive etc.) without reopening the file —
		// but only for zip. Zip listing reads the central directory by random
		// access, while rar/7z/iso listings stream (decompress) the whole
		// archive: far too expensive for a bulk scan over possibly huge
		// files on a network filesystem. Non-zip archives stay archive-file
		// in the plan; `import audio-archive` covers them explicitly.
		if isZip, err := hasZipMagic(f); err == nil && isZip {
			if members, err := archivelib.List(f); err == nil {
				t = ArchiveTieType(archivelib.ModalKind(members))
				return t, metadata.Media{}, bestArchiveCoverMember(members), nil
			}
		}
	}
	return t, metadata.Media{}, "", nil
}

// hasZipMagic reports whether the stream starts with the zip local-file (or
// empty-archive) signature, restoring the read position afterwards.
func hasZipMagic(f io.ReadSeeker) (bool, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	var head [4]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && n == 0 {
		return false, err
	}
	return head[0] == 'P' && head[1] == 'K' && (head[2] == 3 || head[2] == 5), nil
}

// albumKey is the normalized album identity used for merging/splitting: the
// album tag plus the album-level artist (album-artist preferred). The bool is
// false when the file carries no album tag — untagged files never merge.
type albumKey struct {
	artist, album string
}

func albumKeyOf(m metadata.Media) (albumKey, bool) {
	album := normTag(m.Album)
	if album == "" {
		return albumKey{}, false
	}
	artist := m.AlbumArtist
	if artist == "" {
		artist = m.Artist
	}
	return albumKey{artist: normTag(artist), album: album}, true
}

func normTag(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// consistentAlbumArtist returns the album-artist value shared by the tracks
// carrying one. Per-track album-artist tags that merely repeat each track's
// own artist across differing artists do not identify an album artist (some
// rippers write ARTIST into ALBUMARTIST on compilations).
func consistentAlbumArtist(items []metadata.Media) (string, bool) {
	value := ""
	repeatsArtist := true
	for _, m := range items {
		aa := strings.TrimSpace(m.AlbumArtist)
		if aa == "" {
			continue
		}
		if value == "" {
			value = aa
		} else if normTag(aa) != normTag(value) {
			return "", false
		}
		if normTag(aa) != normTag(m.Artist) {
			repeatsArtist = false
		}
	}
	if value == "" {
		return "", false
	}
	if repeatsArtist && mixedArtists(items) {
		return "", false
	}
	return value, true
}

func anyAlbumArtist(items []metadata.Media) bool {
	for _, m := range items {
		if strings.TrimSpace(m.AlbumArtist) != "" {
			return true
		}
	}
	return false
}

// albumLevelArtist resolves the album's display/destination artist: a
// consistent album-artist tag wins; otherwise one shared track artist; when
// the tracks carry different artists the album is a compilation and collapses
// to "Various Artists" (matching tie's media index).
func albumLevelArtist(items []metadata.Media) string {
	if aa, ok := consistentAlbumArtist(items); ok {
		return aa
	}
	seen := map[string]bool{}
	for _, m := range items {
		if a := normTag(m.Artist); a != "" {
			seen[a] = true
		}
	}
	if len(seen) > 1 {
		return "Various Artists"
	}
	counts := map[string]int{}
	for _, m := range items {
		if a := strings.TrimSpace(m.Artist); a != "" {
			counts[a]++
		}
	}
	best, bestN := "", 0
	for a, n := range counts {
		if n > bestN || (n == bestN && a < best) {
			best, bestN = a, n
		}
	}
	return best
}

// groupAlbums clusters scanned audio files into album groups following mode.
// Archives always form their own one-file groups.
func groupAlbums(files []scannedFile, mode GroupMode) []AlbumGroup {
	var groups []AlbumGroup
	byDir := map[string][]scannedFile{}
	var dirs []string
	for _, f := range files {
		if f.isArchive {
			groups = append(groups, AlbumGroup{
				SourceDir:    filepath.Dir(f.path),
				Files:        []string{f.path},
				IsArchive:    true,
				ArchiveCover: f.coverMember,
				Tracks:       1,
				Size:         f.size,
			})
			continue
		}
		d := filepath.Dir(f.path)
		if _, ok := byDir[d]; !ok {
			dirs = append(dirs, d)
		}
		byDir[d] = append(byDir[d], f)
	}
	sort.Strings(dirs)

	switch mode {
	case GroupDir:
		for _, d := range dirs {
			groups = append(groups, dirAlbumGroup(d, byDir[d]))
		}
	case GroupTags:
		groups = append(groups, tagAlbumGroups(byDir, dirs)...)
	default: // GroupAuto
		groups = append(groups, autoAlbumGroups(byDir, dirs)...)
	}
	return groups
}

// dirAlbumGroup is a whole-tree dir group: every file under d imports through
// ImportDir, so Files stays nil (sidecars and subdirectories ride along).
func dirAlbumGroup(d string, members []scannedFile) AlbumGroup {
	g := AlbumGroup{SourceDir: d}
	for _, f := range members {
		g.Tracks++
		g.Size += f.size
		g.metas = append(g.metas, f.meta)
		g.audioPaths = append(g.audioPaths, f.path)
	}
	return g
}

// fileListGroup builds a group over an explicit file list (a split subgroup,
// a merged multi-dir album, or a tag cluster). sourceDir is the common prefix
// of the member paths.
func fileListGroup(members []scannedFile) AlbumGroup {
	g := AlbumGroup{SourceDir: commonDir(memberPaths(members))}
	for _, f := range members {
		g.Files = append(g.Files, f.path)
		g.Tracks++
		g.Size += f.size
		g.metas = append(g.metas, f.meta)
		g.audioPaths = append(g.audioPaths, f.path)
	}
	return g
}

// groupCandidate is a not-yet-final cluster of audio files: either a
// whole-tree dir group or an explicit file list, carrying the album identity
// it may merge under plus any preset destination/warnings.
type groupCandidate struct {
	key      albumKey
	members  []scannedFile
	dir      string // whole-tree group source ("" for file-list candidates)
	dest     string // preset destination (remainder groups: the source path)
	warnings []string
}

// autoAlbumGroups implements the default grouping: directories whose direct
// files carry conflicting album tags are split by tag, and directories
// sharing one album identity merge (multi-disc sets, scattered rips).
func autoAlbumGroups(byDir map[string][]scannedFile, dirs []string) []AlbumGroup {
	byKey := map[albumKey][]int{}
	var candidates []groupCandidate
	add := func(c groupCandidate) {
		idx := len(candidates)
		candidates = append(candidates, c)
		if c.key.album != "" {
			byKey[c.key] = append(byKey[c.key], idx)
		}
	}

	for _, d := range dirs {
		members := byDir[d]
		tagged, untagged := partitionByAlbumTitle(members)
		if len(tagged) <= 1 {
			// A single (or no) album title: one whole-tree dir group. Track
			// artists may differ on a compilation; that is not an album-tag
			// conflict.
			var key albumKey
			for title, ms := range tagged {
				key = albumCandidateKey(d, title, ms)
			}
			add(groupCandidate{key: key, members: members, dir: d})
			continue
		}
		// Conflicting album titles in one directory: split into one file-list
		// group per identity; untagged files form a remainder group placed at
		// the source path.
		for title, ms := range tagged {
			add(groupCandidate{key: albumCandidateKey(d, title, ms), members: ms})
		}
		if len(untagged) > 0 {
			add(groupCandidate{
				members:  untagged,
				dest:     d,
				warnings: []string{"tracks without an album tag"},
			})
		}
	}

	// Merge candidates sharing a key across directories; a key held by a
	// single whole-tree candidate stays a dir group.
	var groups []AlbumGroup
	merged := map[int]bool{}
	for _, idxs := range byKey {
		if len(idxs) == 1 {
			continue
		}
		var members []scannedFile
		for _, idx := range idxs {
			members = append(members, candidates[idx].members...)
			merged[idx] = true
		}
		groups = append(groups, fileListGroup(members))
	}
	for idx, c := range candidates {
		if merged[idx] {
			continue
		}
		var g AlbumGroup
		if c.dir != "" {
			g = dirAlbumGroup(c.dir, c.members)
		} else {
			g = fileListGroup(c.members)
		}
		g.Dest = c.dest
		g.Warnings = append(g.Warnings, c.warnings...)
		groups = append(groups, g)
	}
	return groups
}

// partitionByAlbumTitle splits a directory's files by normalized album title;
// untagged files collect separately. Unlike albumKeyOf it ignores track
// artists: a compilation's songs share the album title while crediting
// different performers, and that is not an album-tag conflict.
func partitionByAlbumTitle(members []scannedFile) (map[string][]scannedFile, []scannedFile) {
	tagged := map[string][]scannedFile{}
	var untagged []scannedFile
	for _, f := range members {
		if title := normTag(f.meta.Album); title != "" {
			tagged[title] = append(tagged[title], f)
		} else {
			untagged = append(untagged, f)
		}
	}
	return tagged, untagged
}

// albumKeyForMembers derives the cross-directory merge key for one album
// cluster: its resolved album-level artist plus the normalized album title.
func albumKeyForMembers(title string, members []scannedFile) albumKey {
	metas := make([]metadata.Media, len(members))
	for i := range members {
		metas[i] = members[i].meta
	}
	return albumKey{artist: normTag(albumLevelArtist(metas)), album: title}
}

// albumCandidateKey is albumKeyForMembers for a directory, except a disc-like
// directory ("CD1", "Disc 2") keys on its parent + album title so a
// multi-disc compilation merges its discs even when one disc credits only a
// single artist and another several.
func albumCandidateKey(dir, title string, members []scannedFile) albumKey {
	if _, ok := parseDiscDir(filepath.Base(dir)); ok {
		return albumKey{artist: "disc:" + normTag(filepath.Dir(dir)), album: title}
	}
	return albumKeyForMembers(title, members)
}

// tagAlbumGroups implements tag-driven clustering: every tagged audio file
// joins its album identity's group regardless of location; untagged files
// form per-directory groups placed at their source paths. No absorption: the
// directory layout is ignored entirely.
func tagAlbumGroups(byDir map[string][]scannedFile, dirs []string) []AlbumGroup {
	byKey := map[albumKey][]scannedFile{}
	var untaggedByDir = map[string][]scannedFile{}
	for _, d := range dirs {
		tagged, untagged := partitionTagged(byDir[d])
		for key, ms := range tagged {
			byKey[key] = append(byKey[key], ms...)
		}
		if len(untagged) > 0 {
			untaggedByDir[d] = untagged
		}
	}
	var groups []AlbumGroup
	for _, members := range byKey {
		groups = append(groups, fileListGroup(members))
	}
	for d, members := range untaggedByDir {
		g := fileListGroup(members)
		g.Warnings = append(g.Warnings, "tracks without an album tag")
		g.Dest = d
		groups = append(groups, g)
	}
	return groups
}

// partitionTagged splits members by album identity: tagged files cluster
// under their key, untagged files collect separately.
func partitionTagged(members []scannedFile) (tagged map[albumKey][]scannedFile, untagged []scannedFile) {
	tagged = map[albumKey][]scannedFile{}
	for _, f := range members {
		if key, ok := albumKeyOf(f.meta); ok {
			tagged[key] = append(tagged[key], f)
		} else {
			untagged = append(untagged, f)
		}
	}
	return tagged, untagged
}

// finalizeAlbumGroup fills the group's aggregated display fields, renders its
// destination, and adds tag-related warnings.
func finalizeAlbumGroup(g *AlbumGroup, tmpl string) {
	if g.IsArchive {
		// Archives carry no readable tags at this level; they import next to
		// their on-disk location and classify themselves as audio-archive.
		g.Artist = ""
		g.Album = strings.TrimSuffix(filepath.Base(g.Files[0]), filepath.Ext(g.Files[0]))
		g.Dest = g.SourceDir
		return
	}
	agg := aggregateMetadata(g.metas)
	g.Artist = agg.AlbumArtist
	if g.Artist == "" {
		g.Artist = agg.Artist
	}
	g.Album = agg.Album
	g.Year = agg.Year
	if g.Dest == "" {
		if tmpl != "" {
			if rendered, err := renderDestTemplate(tmpl, agg); err == nil {
				g.Dest = rendered
			} else {
				g.Warnings = append(g.Warnings, "template not applied: "+err.Error())
			}
		}
		if g.Dest == "" {
			switch {
			case g.WholeTree():
				// Directory identity: mirror the source tree (rule 3).
				g.Dest = g.SourceDir
			case agg.Album != "":
				// A tag cluster has no directory identity; falling back to
				// its mere common directory would dump every template-less
				// cluster of a loose library into the same root. Use the
				// album tag as the leaf instead.
				g.Dest = filepath.Join(g.SourceDir, sanitizePathSegment(agg.Album))
			default:
				g.Warnings = append(g.Warnings, "no destination: template did not render and no album tag")
			}
		}
	}
	if agg.Album == "" {
		g.Warnings = append(g.Warnings, "no album tag")
	}
	if agg.Artist == "" {
		g.Warnings = append(g.Warnings, "no artist tag")
	}
	if mixedArtists(g.metas) {
		if _, ok := consistentAlbumArtist(g.metas); !ok {
			warn := "mixed artists, no album-artist tag"
			if anyAlbumArtist(g.metas) {
				warn = "mixed artists, album-artist varies per track"
			}
			g.Warnings = append(g.Warnings, warn)
		}
	}
}

// mixedArtists reports whether the members carry more than one distinct
// artist tag.
func mixedArtists(metas []metadata.Media) bool {
	seen := map[string]bool{}
	for _, m := range metas {
		if a := normTag(m.Artist); a != "" {
			seen[a] = true
			if len(seen) > 1 {
				return true
			}
		}
	}
	return false
}

// --- disc-aware placement ---

// discDirPattern recognizes a disc directory level: "CD1", "Disc 2",
// "disk 03", also embedded in a longer name ("Album CD1", "Album (Disc 2)").
// The number is captured without leading zeros.
var discDirPattern = regexp.MustCompile(`(?i)\b(?:cd|disc|disk)[ _-]*0*([1-9][0-9]*)\b`)

// parseDiscDir reports whether name looks like a disc directory and, if so,
// which disc number it carries.
func parseDiscDir(name string) (int, bool) {
	m := discDirPattern.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

// cutFirst splits a relative path into its first segment and the remainder.
// deeper is false when rel names a file directly (no directory level).
func cutFirst(rel string) (first, rest string, deeper bool) {
	if i := strings.IndexRune(rel, os.PathSeparator); i >= 0 {
		return rel[:i], rel[i+1:], true
	}
	return rel, "", false
}

// placeAlbumDiscs computes the group's disc-aware destination subpaths
// (AlbumGroup.SubPaths). A multi-disc group (more than one disc number among
// its members, or a disc-total tag above 1) routes each member to its cd<N>
// subdirectory; a single-disc group drops disc-like directory levels so the
// album sits flat at its root. A member's disc number comes from its
// DISCNUMBER tag, falling back to a disc-like directory name ("CD1",
// "Disc 2") because many libraries lack the tag. Members with no disc signal
// at all keep their legacy relative placement. A dir group with a disc
// structure converts to an explicit import (Files + Sidecars + SubPaths) so
// the normalization applies to faithful tree mirrors too; without a disc
// structure every group keeps its legacy placement (SubPaths stays nil).
func placeAlbumDiscs(g *AlbumGroup, tree []pathSize) {
	if g.IsArchive || len(g.audioPaths) == 0 {
		return
	}
	type member struct {
		path, rel string
		disc      int
		discDir   bool // first rel segment is a disc-like directory
	}
	members := make([]member, 0, len(g.audioPaths))
	seen := map[int]bool{}
	multiTotal := false
	for i, p := range g.audioPaths {
		rel, err := filepath.Rel(g.SourceDir, p)
		if err != nil {
			return
		}
		disc, discDir := 0, false
		if first, _, deeper := cutFirst(rel); deeper {
			disc, discDir = parseDiscDir(first)
		}
		if g.metas[i].Disc > 0 {
			disc = g.metas[i].Disc // the tag wins over the directory name
		}
		if disc > 0 {
			seen[disc] = true
		}
		if g.metas[i].DiscTotal > 1 {
			multiTotal = true
		}
		members = append(members, member{p, rel, disc, discDir})
	}
	multi := len(seen) > 1 || multiTotal
	if !multi && len(seen) == 0 {
		return // no disc structure: legacy verbatim placement
	}

	subPaths := map[string]string{}
	counts := map[string]int{}
	changed := false
	place := func(src, rel string, disc int, discDir bool) {
		sp := discSubPath(rel, disc, discDir, multi)
		if sp != filepath.ToSlash(rel) {
			changed = true
		}
		subPaths[src] = sp
		counts[sp]++
	}
	for _, m := range members {
		place(m.path, m.rel, m.disc, m.discDir)
	}
	// A placement that changes nothing keeps the legacy path — in particular
	// a dir group stays an ImportDir mirror (with reconciliation) rather
	// than converting to an additive explicit import for no visible effect.
	if !changed {
		return
	}

	if g.Files == nil {
		// Convert the dir group to an explicit import so the disc structure
		// normalizes; sidecars (cover art, booklets, logs) ride along —
		// dropping them would lose the album's artwork.
		g.Files = append([]string(nil), g.audioPaths...)
		audio := make(map[string]bool, len(g.audioPaths))
		for _, p := range g.audioPaths {
			audio[p] = true
		}
		prefix := g.SourceDir + string(os.PathSeparator)
		for _, tf := range tree {
			if !strings.HasPrefix(tf.path, prefix) || audio[tf.path] {
				continue
			}
			g.Sidecars = append(g.Sidecars, tf.path)
			g.Size += tf.size
			rel, err := filepath.Rel(g.SourceDir, tf.path)
			if err != nil {
				continue
			}
			disc, discDir := 0, false
			if first, _, deeper := cutFirst(rel); deeper {
				disc, discDir = parseDiscDir(first)
			}
			place(tf.path, rel, disc, discDir)
		}
	}

	var collisions []string
	for sp, n := range counts {
		if n > 1 {
			collisions = append(collisions, fmt.Sprintf("%d files map to %s", n, sp))
		}
	}
	sort.Strings(collisions)
	for _, c := range collisions {
		g.Warnings = append(g.Warnings, "destination collision: "+c)
	}
	g.SubPaths = subPaths
}

// discSubPath maps a member's source-relative path to its destination path
// below the album root. A disc-like first segment is replaced by cd<N> in a
// multi-disc group and dropped in a single-disc group; a member whose disc
// number only comes from a tag gains a cd<N> prefix.
func discSubPath(rel string, disc int, discDir, multi bool) string {
	r := filepath.ToSlash(rel)
	if !multi {
		if discDir {
			_, rest, _ := strings.Cut(r, "/")
			return rest
		}
		return r
	}
	if disc == 0 {
		return r // no disc signal: keep the legacy relative placement
	}
	if discDir {
		_, rest, _ := strings.Cut(r, "/")
		return fmt.Sprintf("cd%d/%s", disc, rest)
	}
	return fmt.Sprintf("cd%d/%s", disc, r)
}

// addGroupCoverSidecar attaches the best cover image of an explicit file-list
// group to its album root. The planner already walked the library, so this is
// a pure in-memory lookup; no extra disk I/O.
//
// Only images that belong to this album are considered: those directly in a
// member audio directory or the group's root, and those below art-named
// subfolders (Artwork/, Scans/, …) of them. Other subdirectories are another
// album's business (a split group in a shared folder must not adopt a sibling
// album's cover), and so is an art-named folder that holds audio itself.
// audioDirs is the set of directories containing audio at any depth. Ties
// break on the path, so the choice does not depend on map order.
func addGroupCoverSidecar(g *AlbumGroup, tree []pathSize, audioDirs map[string]bool) {
	if g.IsArchive || g.WholeTree() || len(g.audioPaths) == 0 {
		return
	}
	dirSet := map[string]bool{}
	for _, p := range g.audioPaths {
		dirSet[filepath.Dir(p)] = true
	}
	// A merged multi-disc group keeps its artwork at the album root, above
	// the per-disc directories. Include that root when the audio files are
	// at most one level below it, so a scattered tag cluster does not scan a
	// whole artist tree for unrelated images.
	if g.SourceDir != "" {
		shallow := true
		for _, p := range g.audioPaths {
			rel, err := filepath.Rel(g.SourceDir, p)
			if err != nil || strings.Count(filepath.ToSlash(rel), "/") > 1 {
				shallow = false
				break
			}
		}
		if shallow {
			dirSet[g.SourceDir] = true
		}
	}
	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	type pick struct {
		path      string
		size      int64
		score     int
		nameScore int
	}
	best := pick{score: -1}
	for _, dir := range dirs {
		prefix := dir + string(os.PathSeparator)
		for _, tf := range tree {
			if !strings.HasPrefix(tf.path, prefix) || !isImageName(tf.path) {
				continue
			}
			rel, err := filepath.Rel(dir, tf.path)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			relSlash := filepath.ToSlash(rel)
			if !groupArtPath(dir, relSlash, audioDirs) {
				continue
			}
			nameScore := CoverNameScore(filepath.Base(tf.path))
			score := nameScore + coverPathScore(relSlash)
			if score > best.score || (score == best.score && tf.path < best.path) {
				best = pick{path: tf.path, size: tf.size, score: score, nameScore: nameScore}
			}
		}
	}
	if best.nameScore < 50 { // back/scan/booklet only: leave it to the resolver
		return
	}
	for _, s := range g.Sidecars {
		if s == best.path {
			return // a disc conversion already collected this image
		}
	}
	g.Sidecars = append(g.Sidecars, best.path)
	if g.SubPaths == nil {
		g.SubPaths = map[string]string{}
	}
	g.SubPaths[best.path] = filepath.Base(best.path)
	g.Size += best.size
}

// groupArtPath reports whether an image at rel (slash path below dir) is
// artwork of dir's album: directly in dir, or at most two art-named folder
// levels below it, none of which contains audio.
func groupArtPath(dir, rel string, audioDirs map[string]bool) bool {
	parts := strings.Split(rel, "/")
	folders := parts[:len(parts)-1]
	if len(folders) > 2 {
		return false
	}
	cur := dir
	for _, name := range folders {
		cur = filepath.Join(cur, name)
		if !isArtDirName(name) || audioDirs[cur] {
			return false
		}
	}
	return true
}

// audioDirSet returns every directory that contains a group's audio file, at
// any depth (each audio file marks all of its ancestors).
func audioDirSet(groups []AlbumGroup) map[string]bool {
	set := map[string]bool{}
	for _, g := range groups {
		for _, p := range g.audioPaths {
			for d := filepath.Dir(p); !set[d]; d = filepath.Dir(d) {
				set[d] = true
				if parent := filepath.Dir(d); parent == d {
					break
				}
			}
		}
	}
	return set
}

// warnNestedGroups annotates groups nested inside a whole-tree group: the
// tree import mirrors every file below it, so a nested album's files are
// parented twice — under its own destination and inside the tree's mirror.
// That is legitimate (a file may live in several virtual dirs) but usually
// not intended, so the plan surfaces it.
func warnNestedGroups(groups []AlbumGroup) {
	sep := string(os.PathSeparator)
	for i := range groups {
		if !groups[i].WholeTree() {
			continue
		}
		root := groups[i].SourceDir + sep
		for j := range groups {
			if i == j {
				continue
			}
			nested := strings.HasPrefix(groups[j].SourceDir, root)
			if !nested {
				for _, f := range groups[j].Files {
					if strings.HasPrefix(f, root) {
						nested = true
						break
					}
				}
			}
			if nested {
				groups[j].Warnings = append(groups[j].Warnings,
					"nested inside "+groups[i].SourceDir+" — files also appear in that tree import")
			}
		}
	}
}

// warnDestCollisions annotates album groups whose rendered destination is
// shared with another album group — importing both would merge their files
// into one virtual directory. Archive groups are exempt: they import as
// single files, and files sharing a containing directory is the norm.
func warnDestCollisions(groups []AlbumGroup) {
	count := map[string]int{}
	for _, g := range groups {
		if g.Dest != "" && !g.IsArchive {
			count[g.Dest]++
		}
	}
	for i := range groups {
		if groups[i].IsArchive {
			continue
		}
		if n := count[groups[i].Dest]; n > 1 {
			groups[i].Warnings = append(groups[i].Warnings,
				fmt.Sprintf("destination shared with %d groups", n))
		}
	}
}

// commonDir returns the deepest directory containing every path.
func commonDir(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	dir := filepath.Dir(paths[0])
	sep := string(os.PathSeparator)
	for _, p := range paths[1:] {
		for dir != "." && dir != sep && !strings.HasPrefix(p, dir+sep) {
			dir = filepath.Dir(dir)
		}
	}
	return dir
}

func memberPaths(members []scannedFile) []string {
	paths := make([]string, 0, len(members))
	for _, f := range members {
		paths = append(paths, f.path)
	}
	sort.Strings(paths)
	return paths
}

// --- execution ---

// AlbumImportOptions configures ImportAlbums.
type AlbumImportOptions struct {
	Host          FileHost
	Collection    string
	DirType       string   // label stamped on each album root, e.g. "audio-dir"
	Tags          []string // extra tags applied to every imported file
	ForcedArchive TieType  // archive classification override (usually zero)
	// Progress, when non-nil, is called before each group's import with its
	// index and the total group count.
	Progress func(done, total int, g AlbumGroup)
}

// AlbumImportResult pairs a planned group with its import outcome.
type AlbumImportResult struct {
	Group AlbumGroup
	Err   error
}

// ImportAlbums executes a plan from PlanAlbumImport, importing group by group
// and collecting per-group errors (one failure does not abort the rest).
// Groups without a destination are recorded as errors.
func (tie *TieClient) ImportAlbums(plan []AlbumGroup, opts AlbumImportOptions) []AlbumImportResult {
	tie = tie.In(opts.Collection)
	results := make([]AlbumImportResult, 0, len(plan))
	for i, g := range plan {
		if opts.Progress != nil {
			opts.Progress(i, len(plan), g)
		}
		err := tie.importAlbum(g, opts)
		if err != nil {
			err = fmt.Errorf("import album %s: %w", g.Dest, err)
		}
		results = append(results, AlbumImportResult{Group: g, Err: err})
	}
	return results
}

func (tie *TieClient) importAlbum(g AlbumGroup, opts AlbumImportOptions) error {
	if g.Dest == "" {
		return errors.New("no destination: no destination template rendered")
	}
	switch {
	case g.IsArchive:
		// A single archive blob into the destination directory; no dir-type
		// stamp — the blob itself carries audio-archive.
		uid, err := tie.MkTieDirAll(FileURIScheme + g.Dest)
		if err != nil {
			return err
		}
		if err := tie.ImportFile(g.Files[0], opts.Host, opts.Tags, uid, opts.ForcedArchive); err != nil {
			return err
		}
		if g.ArchiveCover != "" {
			if err := tie.setArchiveCoverFromFile(uid, g.Files[0], g.ArchiveCover, opts.Host); err != nil {
				tie.log().Warn("archive cover not imported", "archive", g.Files[0], "error", err)
			}
		}
		return nil
	case g.WholeTree():
		return tie.ImportDir(g.SourceDir, opts.Host, opts.DirType, opts.Tags, g.Dest, opts.ForcedArchive)
	default:
		return tie.importAlbumFiles(g, opts)
	}
}

// importAlbumFiles imports an explicit file list (a merged, split or
// tag-clustered group, or a disc-converted dir group) under the group's
// destination. It is a plan builder for executeImport (§7.9): member placement
// follows the group's SubPaths when planned (disc-aware cd<N> routing), else
// subdirectories below SourceDir are preserved.
//
// Unlike ImportDir the plan is purely additive — no reconciliation — because the
// file list is a subset view: versioning away children this group did not place
// would destroy files belonging to other albums sharing the directory.
func (tie *TieClient) importAlbumFiles(g AlbumGroup, opts AlbumImportOptions) error {
	p := importPlan{
		Root:         FileURIScheme + g.Dest,
		Tags:         opts.Tags,
		DirType:      opts.DirType,
		StampDirType: true,
	}

	all := make([]string, 0, len(g.Files)+len(g.Sidecars))
	all = append(all, g.Files...)
	all = append(all, g.Sidecars...)

	dirs := map[string]bool{".": true}
	total := 0
	for _, f := range all {
		rel, ok := g.SubPaths[f]
		if !ok {
			var err error
			if rel, err = filepath.Rel(g.SourceDir, f); err != nil {
				return err
			}
		}
		rel = filepath.ToSlash(rel)
		status := putlib.Upload(opts.Host.URL, f, putlib.PutConfig{Client: HTTPClientFor(opts.Host), Store: opts.Host.Store})
		if status.ErrorMsg != "" {
			return fmt.Errorf("upload %s: %s", f, status.ErrorMsg)
		}
		x := status.LastItem
		tieType, media := ingestFor(tie, f)
		p.Items = append(p.Items, planItem{
			Src:       f,
			Rel:       rel,
			Hash:      x.Hash,
			Size:      x.Size,
			MediaType: x.MediaType,
			TieType:   applyArchiveOverride(tieType, opts.ForcedArchive),
			Metadata:  media,
		})
		total += x.Size
		for cur := path.Dir(rel); cur != "." && cur != ""; cur = path.Dir(cur) {
			dirs[cur] = true
		}
	}

	// Every directory the items sit in, so each node gets a name and the album
	// aggregates of the files below it — a file at "CD1/disc 2/x.flac" must not
	// leave the intermediate "CD1" node anonymous.
	p.Dirs = append(p.Dirs, planDir{Rel: ".", Name: path.Base(g.Dest), Size: total})
	for rel := range dirs {
		if rel == "." {
			continue
		}
		p.Dirs = append(p.Dirs, planDir{Rel: rel, Name: path.Base(rel)})
	}
	return tie.executeImport(p)
}
