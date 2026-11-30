package joblog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// writeLines appends n lines of `size` bytes each and returns the joined log
// as it would have been stored uncapped.
func writeLines(s *Sink, n, size int) string {
	var whole strings.Builder
	for i := 0; i < n; i++ {
		line := fmt.Sprintf("line %06d %s", i, strings.Repeat("x", size))
		s.Append(line)
		whole.WriteString(line + "\n")
	}
	return whole.String()
}

func TestInlineWhileSmall(t *testing.T) {
	s := New(1024, "")
	defer s.Close()
	whole := writeLines(s, 10, 20)
	if got := s.Inline(); got != whole {
		t.Errorf("small log was altered:\n got %q\nwant %q", got, whole)
	}
	if s.Truncated() {
		t.Error("Truncated() on a log that fits")
	}
	if s.Bytes() != int64(len(whole)) {
		t.Errorf("Bytes() = %d, want %d", s.Bytes(), len(whole))
	}
}

// The cap is a hard bound on what the wire and the store carry, and the
// marker has to add up.
func TestBoundedInlineAndMarker(t *testing.T) {
	const maxInline = 4096
	s := New(maxInline, "")
	defer s.Close()
	whole := writeLines(s, 500, 40)
	if !strings.Contains(whole, "\n") {
		t.Fatal("fixture is not multi-line")
	}

	inline := s.Inline()
	if len(inline) > maxInline+256 {
		t.Errorf("inline view is %d bytes, over the %d budget plus its marker", len(inline), maxInline)
	}
	if !s.Truncated() {
		t.Error("Truncated() false after overflowing the budget")
	}
	if first := strings.SplitN(whole, "\n", 2)[0]; !strings.HasPrefix(inline, first) {
		t.Error("the head of the log was not kept: the inline view does not start with the first line")
	}
	last := strings.TrimSuffix(whole, "\n")
	last = last[strings.LastIndex(last, "\n")+1:]
	if !strings.HasSuffix(strings.TrimSuffix(inline, "\n"), last) {
		t.Error("the tail of the log was not kept: the inline view does not end with the last line")
	}
	if !strings.Contains(inline, "middle elided") {
		t.Error("the inline view does not say what it left out")
	}
	// The marker must state the window it shows, and it must add up against
	// the budget. fmt.Sscanf matches from the start of its input, so find the
	// marker first.
	markerAt := strings.Index(inline, "[... ")
	if markerAt < 0 {
		t.Fatal("no elision marker in the inline view")
	}
	var headN, tailN int
	if _, err := fmt.Sscanf(inline[markerAt:],
		"[... middle elided: keeping roughly the first %d bytes and the last %d bytes",
		&headN, &tailN); err != nil {
		t.Fatalf("marker is not in the documented shape: %v\nmarker: %q", err, inline[markerAt:markerAt+160])
	}
	if headN+tailN > maxInline {
		t.Errorf("marker claims %d bytes shown, over the %d budget", headN+tailN, maxInline)
	}
	if shown := headN + tailN; int64(shown) >= s.Bytes() {
		t.Errorf("marker claims %d bytes shown of a %d byte log: nothing was elided", shown, s.Bytes())
	}
	if s.Bytes() != int64(len(whole)) {
		t.Errorf("Bytes() = %d, want the whole log's %d bytes", s.Bytes(), len(whole))
	}
	// The record has to keep the size of the whole log, since the marker no
	// longer carries it: this is what tells a reader how much is missing.
	if s.Bytes() > int64(headN+tailN) && !s.Truncated() {
		t.Error("Truncated() false while the window is smaller than the log")
	}
}

// The spill file must be the log, byte for byte, whatever the inline view did.
func TestSpillFileHoldsTheWholeLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "job-1.log")
	s := New(2048, path)
	whole := writeLines(s, 2000, 33)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != whole {
		t.Errorf("spill file is %d bytes, want the whole %d-byte log", len(b), len(whole))
	}
	if s.Bytes() != int64(len(b)) {
		t.Errorf("Bytes() = %d, spill file is %d", s.Bytes(), len(b))
	}
}

func TestNoSpillStillBounds(t *testing.T) {
	s := New(512, "")
	defer s.Close()
	writeLines(s, 100, 40)
	if len(s.Inline()) > 512+256 {
		t.Errorf("inline view escaped its budget without a spill file: %d bytes", len(s.Inline()))
	}
}

// A log is written by two goroutines and read by the status path while it
// runs; the inline view must always be valid and bounded.
func TestConcurrentAppendAndRead(t *testing.T) {
	s := New(8192, filepath.Join(t.TempDir(), "job.log"))
	defer s.Close()

	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				s.Append(fmt.Sprintf("goroutine %d line %d %s", g, i, strings.Repeat("y", 40)))
			}
		}(g)
	}
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 2; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got := s.Inline(); len(got) > 8192+256 {
					t.Errorf("inline view grew to %d bytes during the run", len(got))
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()

	if s.Bytes() == 0 {
		t.Fatal("nothing recorded")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) != s.Bytes() {
		t.Errorf("spill file %d bytes, sink counted %d", len(b), s.Bytes())
	}
}

// A spill failure (bad path) must not break logging or the job.
func TestSpillFailureIsSurvivable(t *testing.T) {
	// A path whose parent is a regular file: MkdirAll cannot succeed under it.
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := New(256, filepath.Join(blocked, "job.log"))
	writeLines(s, 50, 30)
	inline := s.Inline()
	if len(inline) > 256+256 {
		t.Errorf("inline view unbounded after a spill failure: %d bytes", len(inline))
	}
	if s.Bytes() == 0 {
		t.Error("a spill failure lost the byte count")
	}
	if err := s.Close(); err == nil {
		t.Error("Close() hid the spill error")
	}
}

func TestAppendAfterCloseIsIgnored(t *testing.T) {
	s := New(1024, filepath.Join(t.TempDir(), "job.log"))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.Append("late")
	if s.Bytes() != 0 {
		t.Errorf("Bytes() = %d after Close(), want 0", s.Bytes())
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close(): %v", err)
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Error("a job that logged nothing should leave no spill file")
	}
}

// The head and tail must break on line boundaries: a truncated log that cuts
// a line in half is harder to read than one that does not. The budget here is
// deliberately close to the smallest one that leaves room for a window at all:
// the marker's text and the line-boundary slack are reserved first, and below
// roughly 1 KiB what is left for the tail is a byte or two.
func TestCutsFallOnLineBoundaries(t *testing.T) {
	s := New(2048, "")
	defer s.Close()
	for i := 0; i < 60; i++ {
		s.Append(fmt.Sprintf("line %d %s", i, strings.Repeat("z", 30)))
	}
	inline := s.Inline()
	markerAt := strings.Index(inline, "[... ")
	if markerAt <= 0 {
		t.Fatalf("no marker: %q", inline)
	}
	if inline[markerAt-1] != '\n' {
		t.Errorf("the head was cut mid-line: %q", inline[max(0, markerAt-40):markerAt+8])
	}
	endOfMarker := strings.Index(inline[markerAt:], "]")
	if endOfMarker < 0 {
		t.Fatal("marker is unterminated")
	}
	after := inline[markerAt+endOfMarker+1:]
	if !strings.HasPrefix(after, "\nline ") {
		t.Errorf("the tail starts mid-line: %q", after)
	}
}

// A client following the log works out where to resume by finding its last
// printed line inside the current view. That only holds while the marker's
// wording is fixed and the head stays put, so the window sizes are constants
// and the running totals are not part of the text.
func TestViewShapeIsStableOnceSplit(t *testing.T) {
	s := New(2048, filepath.Join(t.TempDir(), "job.log"))
	defer s.Close()
	writeLines(s, 200, 40)
	first := s.Inline()
	head := first[:strings.Index(first, "\n[... ")]
	marker := markerOf(t, first)

	writeLines(s, 400, 40)
	again := s.Inline()
	if !strings.HasPrefix(again, head) {
		t.Error("the head of the view moved: a follower would reprint it")
	}
	if got := markerOf(t, again); got != marker {
		t.Errorf("the marker changed wording between polls:\n was %q\n now %q", marker, got)
	}
}

func markerOf(t *testing.T, view string) string {
	t.Helper()
	i := strings.Index(view, "[... ")
	if i < 0 {
		t.Fatal("no marker in the inline view")
	}
	j := strings.Index(view[i:], "]")
	if j < 0 {
		t.Fatal("unterminated marker")
	}
	return view[i : i+j+1]
}

// AppendBounded is the guard for the record's other growing fields: the same
// head/marker/tail policy as the sink, for a caller holding a plain string.
func TestAppendBoundedKeepsHeadAndTail(t *testing.T) {
	const max = 1000
	field := ""
	for i := 0; i < 200; i++ {
		field = AppendBounded(max, field, fmt.Sprintf("err %03d %s", i, strings.Repeat("e", 20)))
		if len(field) > max {
			t.Fatalf("field grew to %d bytes with a %d byte budget after %d lines", len(field), max, i+1)
		}
	}
	if !strings.HasPrefix(field, "err 000 ") {
		t.Errorf("the first line was not kept: %q", field[:40])
	}
	if !strings.HasSuffix(field, "err 199 "+strings.Repeat("e", 20)) {
		t.Errorf("the newest line was not kept: %q", field[len(field)-60:])
	}
	if !strings.Contains(field, "middle elided") {
		t.Error("the bounded field does not say it dropped anything")
	}
}

// One oversized line has to be bounded too: the previous behavior was to
// store it whole, which is how a single huge line became a 230 MB value.
func TestAppendBoundedCutsASingleOversizedLine(t *testing.T) {
	got := AppendBounded(512, "", strings.Repeat("h", 100_000))
	if len(got) > 512 {
		t.Errorf("one oversized line produced %d bytes with a 512 byte budget", len(got))
	}
	if !strings.Contains(got, "middle elided") {
		t.Error("no marker on a cut single line")
	}
}

// Small fields must be untouched: the common case is a handful of error lines,
// and a bounded join that changed them would break what callers assert.
func TestAppendBoundedLeavesSmallFieldsAlone(t *testing.T) {
	got := AppendBounded(1024, "first", "second")
	if got != "first\nsecond" {
		t.Errorf("AppendBounded changed a small field: %q", got)
	}
	if got := AppendBounded(1024, "", "only"); got != "only" {
		t.Errorf("AppendBounded changed the first line: %q", got)
	}
}

// View reshapes a log that already exists in one piece, which is what a store
// rebuild does to records written before the cap existed.
func TestViewBoundsAnExistingLog(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&b, "line %04d %s\n", i, strings.Repeat("v", 40))
	}
	whole := b.String()

	if got := View(4096, "short text"); got != "short text" {
		t.Errorf("View altered text that fits: %q", got)
	}

	got := View(4096, whole)
	if len(got) > 4096 {
		t.Errorf("View returned %d bytes for a 4096 byte budget", len(got))
	}
	if !strings.HasPrefix(got, "line 0000 ") {
		t.Error("View dropped the start of the log")
	}
	if !strings.HasSuffix(got, fmt.Sprintf("line 1999 %s\n", strings.Repeat("v", 40))) {
		t.Error("View dropped the end of the log")
	}
	if !strings.Contains(got, "the complete log is available from this runner") {
		t.Error("View does not say where the rest of the log is")
	}
}

// The path this replaces rebuilt the whole field for every line appended, so a
// job's cost grew quadratically with its output: the last line of a 230 MB log
// copied 230 MB, and every status poll copied it again on top. These benches
// are the regression guard for that shape — the steady-state cost of a line
// must not grow with the log.
func BenchmarkSinkAppend(b *testing.B) {
	line := strings.Repeat("x", 200)
	for _, maxInline := range []int{8 * 1024, joblogDefaultForBench} {
		b.Run(fmt.Sprintf("budget=%d", maxInline), func(b *testing.B) {
			s := New(maxInline, "")
			defer s.Close()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.Append(line)
			}
		})
	}
}

// Inline is what a status poll pays for. Its cost is the window, not the log,
// however many megabytes have gone past.
func BenchmarkSinkInlineView(b *testing.B) {
	s := New(joblogDefaultForBench, "")
	defer s.Close()
	for i := 0; i < 200_000; i++ {
		s.Append(fmt.Sprintf("line %07d %s", i, strings.Repeat("y", 200)))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.Inline()
	}
}

const joblogDefaultForBench = 64 * 1024

// A spilled log is one container's raw output, which can carry the data the job
// was handed. It must not be readable by other accounts on the runner: the API
// that serves it gates on the image's DeployKey, and the file may not be more
// open than that endpoint.
func TestSpillFileIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "job.log")
	s := New(1024, path)
	defer s.Close()
	s.Append("output the job was given")
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("spill file mode %v: readable beyond the owner", fi.Mode().Perm())
	}
	if di, err := os.Stat(filepath.Dir(path)); err == nil && di.Mode().Perm()&0o077 != 0 {
		t.Errorf("log directory mode %v: listable beyond the owner", di.Mode().Perm())
	}
}

// The default budget is what the store can afford: keep it small enough that
// the index cost of one job's log stays in the single-digit megabytes.
func TestDefaultBudgetIsBounded(t *testing.T) {
	if DefaultMaxInline > 128*1024 {
		t.Errorf("DefaultMaxInline = %d, too large for the store's ~127x index cost", DefaultMaxInline)
	}
	s := New(0, "")
	defer s.Close()
	if s.max != DefaultMaxInline {
		t.Errorf("New(0) budget = %d, want the default %d", s.max, DefaultMaxInline)
	}
}
