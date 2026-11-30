package main

import (
	"strings"
	"testing"
)

// While the log fits the job record, the view only grows, and the delta is
// what was appended.
func TestLogDeltaGrowingView(t *testing.T) {
	if got := logDelta("", "a\nb\n"); got != "a\nb\n" {
		t.Errorf("first view printed %q, want the whole view", got)
	}
	if got := logDelta("a\nb\n", "a\nb\nc\n"); got != "c\n" {
		t.Errorf("growing view printed %q, want \"c\\n\"", got)
	}
	if got := logDelta("a\nb\n", "a\nb\n"); got != "" {
		t.Errorf("unchanged view printed %q, want nothing", got)
	}
}

// Once the log outgrows the record the view is head + marker + tail, and new
// output arrives by the window sliding. The follow has to keep printing the
// new lines instead of going silent or reprinting the head.
func TestLogDeltaSlidingWindow(t *testing.T) {
	marker := "[... middle elided: keeping roughly the first 16384 bytes and the last 49152 bytes ...]"
	before := "HEAD LINE\n" + marker + "\nl1\nl2\n"
	after := "HEAD LINE\n" + marker + "\nl2\nl3\nl4\n"

	got := logDelta(before, after)
	if got != "\nl3\nl4\n" {
		t.Errorf("sliding window printed %q, want \"\\nl3\\nl4\\n\"", got)
	}
}

// A log that repeats the same line is the common case (progress output), and
// the window keeps the newest copies: aligning on the first occurrence would
// print lines twice, so the alignment takes the last.
func TestLogDeltaRepeatedLines(t *testing.T) {
	before := "HEAD\n[... middle elided ...]\nsame\nsame\n"
	after := "HEAD\n[... middle elided ...]\nsame\nsame\nsame\n"

	if got := logDelta(before, after); got != "same\n" {
		t.Errorf("repeated lines printed %q, want the one new occurrence", got)
	}
}

// When output arrives faster than the poll rate, the line the follow last
// printed can already be out of the window. Going silent would be the
// unusable failure, so the follow says what happened and shows the newest
// part of the window.
func TestLogDeltaWindowMovedPast(t *testing.T) {
	before := "HEAD\n[... middle elided ...]\nl1\nl2\n"
	after := "HEAD\n[... middle elided ...]\nl9\nl10\n"

	got := logDelta(before, after)
	if !strings.Contains(got, "window moved on") {
		t.Errorf("no marker explaining the gap: %q", got)
	}
	if !strings.Contains(got, "l9\nl10\n") {
		t.Errorf("the newest lines were not printed: %q", got)
	}
	if strings.Contains(got, "HEAD") {
		t.Errorf("the head was reprinted after the window moved: %q", got)
	}
}

// lastLineStart is what the alignment rests on: it must match whole lines only
// and return the newest match.
func TestLastLineStart(t *testing.T) {
	view := "alpha\nbeta gamma\ngamma\n"
	if got := lastLineStart(view, "gamma"); got != len("alpha\nbeta gamma\n") {
		t.Errorf("lastLineStart found the line at %d, want the second occurrence", got)
	}
	if got := lastLineStart(view, "amm"); got >= 0 {
		t.Errorf("lastLineStart matched a substring at %d, want no match", got)
	}
	if got := lastLineStart("no trailing newline", "no trailing newline"); got != 0 {
		t.Errorf("lastLineStart on a view without a trailing newline = %d, want 0", got)
	}
}
