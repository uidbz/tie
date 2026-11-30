// Package joblog keeps the log of a running job in two shapes: a bounded
// inline copy, which is what travels on the status wire and into the job
// history, and the full bytes in a spill file for whoever debugs the job
// afterwards.
//
// The inline copy has to be bounded. The job record is read constantly (status
// polling, the list and statistics paths), and the embedded store indexes
// every byte of every stored value: a single 230 MB log made the record, every
// read of it, and the whole collection's index cost 30 GB of memory and 41 s
// of startup. An unbounded log is not a disk-space question, it is a cost
// charged against every request that touches the job.
//
// The inline view keeps the head and the tail and names what it left out,
// because the first lines usually say how a job was invoked and the last lines
// say how it failed, while the middle is usually repetition. The spill file
// keeps everything, in order, so nothing is lost.
package joblog

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultMaxInline is the inline budget when none is configured. It is
// deliberately modest because the store's index cost of a value is measured at
// roughly 127x the value: 64 KiB inline is about 8 MB of index per job, where
// 256 KiB would be about 32 MB. The spill file carries the rest at ordinary
// file cost.
const DefaultMaxInline = 64 * 1024

// headFraction is the share of the budget reserved for the head of the log;
// the rest goes to the tail, which is where the failure usually is.
const headFraction = 0.25

// markerReserve holds back enough of the budget for the "elided" marker, so
// the rendered inline view stays inside the budget instead of adding the
// marker on top of it.
const markerReserve = 256

// Sink accumulates one job's log. It is safe for concurrent use: a local run
// writes stdout and stderr from two goroutines while the API reads the inline
// view for status polling.
type Sink struct {
	mu sync.Mutex

	max      int
	headKeep int
	tailKeep int

	// While the log still fits inline, buf holds all of it and head/tail are
	// unused. Once it does not, buf is released and head/tail take over;
	// shown() then counts less than total, and Inline() inserts the marker.
	buf  []byte
	head []byte
	tail []byte
	// split marks the switch; it is never undone (a log does not get
	// shorter), so the marker does not flicker in and out between polls.
	split bool

	total int64

	path string
	f    *os.File
	w    *bufio.Writer
	// spillErr is reported once: a log that cannot be spilled must still let
	// the job run, and a warning per line would be worse than the problem.
	spillErr error
	closed   bool
}

// New returns a sink keeping at most maxInline bytes of log inline; 0 selects
// DefaultMaxInline. When path is not empty, the full log is appended to that
// file, created on the first line so a job that logs nothing leaves nothing.
func New(maxInline int, path string) *Sink {
	if maxInline <= 0 {
		maxInline = DefaultMaxInline
	}
	headKeep, tailKeep := window(maxInline)
	return &Sink{
		max:      maxInline,
		headKeep: headKeep,
		tailKeep: tailKeep,
		path:     path,
	}
}

// window splits an inline budget into a head and a tail. What is held back is
// the marker's text plus the slack a line boundary may cost, so the rendered
// view stays inside the budget instead of adding both on top of it.
func window(max int) (headKeep, tailKeep int) {
	headKeep = int(float64(max) * headFraction)
	if headKeep < 1 {
		headKeep = 1
	}
	tailKeep = max - headKeep - markerReserve - lineSlack
	if tailKeep < 1 {
		tailKeep = 1
	}
	return headKeep, tailKeep
}

// renderWindow renders the head, the marker, and the tail of an existing text.
func renderWindow(text string, headKeep, tailKeep int, elsewhere string) string {
	b := []byte(text)
	headEnd := cutForward(b, headKeep, lineSlack)
	tailStart := len(b) - tailKeep
	if tailStart < headEnd {
		tailStart = headEnd
	}
	tailStart = cutForward(b, tailStart, lineSlack)
	marker := elisionMarker(headKeep, tailKeep, elsewhere)
	if tailStart >= len(b) {
		return string(b[:headEnd]) + "\n" + marker
	}
	return string(b[:headEnd]) + "\n" + marker + "\n" + string(b[tailStart:])
}

// View returns the bounded inline view of a log that already exists, as one
// text rather than line by line: the whole thing when it fits the budget,
// otherwise the head, a marker, and the tail. A store rebuild uses it to put a
// record written before the log cap existed into the shape the cap defines,
// with the bytes over the cap moved out to a file.
func View(max int, text string) string {
	if max <= 0 {
		max = DefaultMaxInline
	}
	if len(text) <= max {
		return text
	}
	headKeep, tailKeep := window(max)
	return renderWindow(text, headKeep, tailKeep, "the complete log is available from this runner")
}

// Append adds one log line. The separator is the sink's, matching how the job
// record joins log lines, so total accounts for every byte of the joined field.
func (s *Sink) Append(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.spill(line)
	s.total += int64(len(line) + 1)

	if !s.split {
		if s.total <= int64(s.max) {
			s.buf = append(s.buf, line...)
			s.buf = append(s.buf, '\n')
			return
		}
		// The lines so far move to head/tail; the line that no longer fits
		// then follows the same path as every later one.
		s.startSplitLocked()
	}

	s.tail = append(s.tail, line...)
	s.tail = append(s.tail, '\n')
	if over := len(s.tail) - s.tailKeep; over > 0 {
		cut := cutForward(s.tail, over, lineSlack)
		s.tail = append(s.tail[:0], s.tail[cut:]...)
	}
}

// startSplitLocked moves from the whole-log buffer to the head/tail view. It
// runs once per sink, on the first line that no longer fits inline, and it
// copies because the tail is trimmed in place afterwards.
func (s *Sink) startSplitLocked() {
	cut := cutForward(s.buf, s.headKeep, lineSlack)
	s.head = append([]byte(nil), s.buf[:cut]...)
	rest := s.buf[cut:]
	s.buf = nil
	s.split = true
	if over := len(rest) - s.tailKeep; over > 0 {
		cut2 := cutForward(rest, over, lineSlack)
		s.tail = append([]byte(nil), rest[cut2:]...)
		return
	}
	s.tail = append([]byte(nil), rest...)
}

// Inline returns the bounded inline view: the whole log while it fits,
// otherwise the head, a marker naming what was left out, and the tail.
func (s *Sink) Inline() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.split {
		return string(s.buf)
	}
	out := make([]byte, 0, len(s.head)+len(s.tail)+len(s.markerLocked())+2)
	out = append(out, s.head...)
	out = append(out, '\n')
	out = append(out, s.markerLocked()...)
	out = append(out, '\n')
	out = append(out, s.tail...)
	return string(out)
}

// markerLocked explains the gap. Its text is deliberately fixed once the split
// happens: a client following the log prints new content by finding where its
// last printed line sits in the new view, so a marker whose wording changed
// between polls would be reprinted forever. The running totals are not lost,
// they are the job record's log_bytes field.
func (s *Sink) markerLocked() []byte {
	// The configured window sizes, not the current lengths: the tail is still
	// filling for the first polls after the split, and text that changes is
	// text a follower would reprint. The full log is named as something the
	// runner serves, not as a path on the runner's disk.
	return []byte(elisionMarker(s.headKeep, s.tailKeep, "the complete log is available from this runner"))
}

// elisionMarker explains a bounded view: what it keeps, and where the rest
// can be found. One wording for the log sink and for AppendBounded, so a
// reader (and a test) learns one shape.
func elisionMarker(headKeep, tailKeep int, elsewhere string) string {
	if elsewhere != "" {
		elsewhere = "; " + elsewhere
	}
	return fmt.Sprintf("[... middle elided: keeping roughly the first %d bytes and the last %d bytes%s ...]",
		headKeep, tailKeep, elsewhere)
}

// AppendBounded joins line to an existing newline-joined text field and keeps
// at most max bytes of the result, dropping the middle the way Sink does. It
// exists for the record's other growing fields — a job's error output, mostly
// — which have no spill file and no reason to reach megabytes, but can: one
// error marker per output line is enough, and every byte of a stored value is
// indexed and resent on every read. A max of 0 selects DefaultMaxInline.
func AppendBounded(max int, orig, line string) string {
	if max <= 0 {
		max = DefaultMaxInline
	}
	// Bound the incoming line first: joining an oversized line to a bounded
	// field would hold the whole thing transiently, which is the very cost
	// this function exists to avoid. A line that had to be cut says so in the
	// result even if the remainder now fits, because a field that silently
	// lost half a line is worse than one with a marker in it.
	truncated := false
	if len(line) > max {
		line = line[:cutStringForward(line, max, lineSlack)]
		truncated = true
	}
	joined := line
	if orig != "" {
		joined = orig + "\n" + line
	}
	if len(joined) <= max && !truncated {
		return joined
	}
	headKeep, tailKeep := window(max)
	return renderWindow(joined, headKeep, tailKeep, "")
}

// Bytes is the size of the whole log, including bytes not shown inline, so a
// truncated log in the job history still says how big it was.
func (s *Sink) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// Truncated reports whether the inline view left anything out.
func (s *Sink) Truncated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.split && s.total > int64(len(s.head))+int64(len(s.tail))
}

// Path is the spill file; empty when spilling is disabled.
func (s *Sink) Path() string { return s.path }

// Flush pushes buffered spill bytes to the file.
func (s *Sink) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w == nil {
		return s.spillErr
	}
	return s.w.Flush()
}

// Close flushes and releases the spill file. Closing twice is harmless.
func (s *Sink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.f == nil {
		return s.spillErr
	}
	err := s.w.Flush()
	if cerr := s.f.Close(); err == nil {
		err = cerr
	}
	s.w, s.f = nil, nil
	if err != nil {
		return err
	}
	return s.spillErr
}

// spill appends one line to the spill file, opening it on demand.
func (s *Sink) spill(line string) {
	if s.path == "" {
		return
	}
	if s.f == nil {
		if s.spillErr != nil {
			return // already gave up on this file
		}
		// Owner-only: this file holds a container's raw output, which can carry
		// data the job was given. The API gates it with the image's DeployKey;
		// the file must not be more open than the endpoint that serves it.
		if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
			s.noteSpillErr(err)
			return
		}
		f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			s.noteSpillErr(err)
			return
		}
		s.f, s.w = f, bufio.NewWriterSize(f, 32*1024)
	}
	if _, err := s.w.WriteString(line + "\n"); err != nil {
		s.noteSpillErr(err)
	}
}

func (s *Sink) noteSpillErr(err error) {
	s.spillErr = err
	slog.Warn("job log spill failed; keeping only the bounded inline copy",
		"path", s.path, "error", err)
}

// lineSlack bounds how far past the intended cut a line boundary may be
// honoured. A log can contain one absurd line — that is the case this
// bounding exists for — and following "the next newline" to its end would then
// blow the budget in one step. Past the slack the cut is a plain byte cut.
const lineSlack = 512

// cutForward returns an index at or after want where a line ends: the first
// newline within slack, otherwise want itself.
func cutForward(b []byte, want, slack int) int {
	if want >= len(b) {
		return len(b)
	}
	limit := min(want+slack, len(b))
	if i := bytes.IndexByte(b[want:limit], '\n'); i >= 0 {
		return want + i + 1
	}
	return want
}

// cutStringForward is cutForward for a string, so bounding an incoming line
// does not mean copying it.
func cutStringForward(s string, want, slack int) int {
	if want >= len(s) {
		return len(s)
	}
	limit := min(want+slack, len(s))
	if i := strings.IndexByte(s[want:limit], '\n'); i >= 0 {
		return want + i + 1
	}
	return want
}
