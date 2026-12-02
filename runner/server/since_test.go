package server

// parseSince is the one grammar behind the since filter on /api/jobs,
// /api/pipelines and /api/stats. The order of its parsers is part of the
// contract: a bare integer is a Unix timestamp, including zero.

import (
	"testing"
	"time"
)

func TestParseSince(t *testing.T) {
	now := time.Now()
	thirtyDaysAgo := now.Add(-30 * 24 * time.Hour).Unix()

	cases := []struct {
		name      string
		in        string
		want      int64
		tolerance time.Duration
	}{
		{name: "epoch zero means everything", in: "0", want: 0},
		{name: "epoch seconds", in: "1764000000", want: 1764000000},
		{name: "bare number is epoch, not a duration", in: "30", want: 30},
		{name: "day count", in: "30d", want: thirtyDaysAgo, tolerance: time.Minute},
		{name: "Go duration", in: "720h", want: thirtyDaysAgo, tolerance: time.Minute},
		{name: "empty uses the 30-day default", in: "", want: thirtyDaysAgo, tolerance: time.Minute},
		{name: "garbage uses the 30-day default", in: "soon", want: thirtyDaysAgo, tolerance: time.Minute},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSince(tc.in)
			if tc.tolerance == 0 {
				if got != tc.want {
					t.Fatalf("parseSince(%q) = %d, want %d", tc.in, got, tc.want)
				}
				return
			}
			if d := time.Duration(got-tc.want) * time.Second; d < -tc.tolerance || d > tc.tolerance {
				t.Fatalf("parseSince(%q) = %d, want ~%d (±%v)", tc.in, got, tc.want, tc.tolerance)
			}
		})
	}
}
