package player

import (
	"io"
	"testing"
)

// panicSeekDecoder is an AudioDecoder whose SeekTo panics — standing in for a
// decoder that does not guard a non-seekable stream. flac.Stream.Seek, for one,
// type-asserts its reader to io.ReadSeeker and panics when it is not, which
// used to take the decoder thread — and with it the whole app — down on a seek
// during streaming.
type panicSeekDecoder struct{}

func (panicSeekDecoder) SampleRate() int    { return 44100 }
func (panicSeekDecoder) Channels() int      { return 2 }
func (panicSeekDecoder) BitsPerSample() int { return 16 }
func (panicSeekDecoder) ReadSamples([]float32) (int, error) { return 0, io.EOF }
func (panicSeekDecoder) SeekTo(int64) error {
	panic("io.ReadSeeker type assertion on a non-seekable stream")
}
func (panicSeekDecoder) Position() int64 { return 0 }
func (panicSeekDecoder) Duration() int64 { return -1 }
func (panicSeekDecoder) Close() error    { return nil }

// TestSafeSeekToRecovers verifies a panicking SeekTo is turned into an error
// rather than crashing the decoder thread.
func TestSafeSeekToRecovers(t *testing.T) {
	if err := safeSeekTo(panicSeekDecoder{}, 100); err == nil {
		t.Fatal("safeSeekTo returned nil; want the recovered panic as an error")
	}
}

// TestFLACSeekToNonSeekableIsAnError verifies the FLAC decoder's seekability
// guard: a decoder opened from a non-seekable stream (a live HTTP body) reports
// a clean seek error instead of panicking inside flac.Stream.Seek.
func TestFLACSeekToNonSeekableIsAnError(t *testing.T) {
	d := &FLACDecoder{seekable: false, duration: 1000}
	if err := d.SeekTo(100); err == nil {
		t.Fatal("SeekTo on a non-seekable FLAC returned nil; want an error")
	}
}