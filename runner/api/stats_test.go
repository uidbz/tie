package api

import (
	"encoding/json"
	"testing"
)

// The stats reply embeds the aggregate, so the fleet report has to arrive
// without disturbing a single existing field. Two things can go wrong there, and
// both are easy to do by accident, so they are pinned rather than trusted.

// A field named "Failed" on the reply would win the wire key against the
// embedded JobStats.Failed — the count of failed jobs — and the count would
// vanish from the answer with nothing to show for it. Hence MissingBackends, and
// hence this test.
func TestStatsReplyKeepsTheFailedJobCount(t *testing.T) {
	reply := StatsReply{
		JobStats: JobStats{
			Total:     417,
			Failed:    30,
			Succeeded: 380,
		},
		MissingBackends: []MissingBackend{{Backend: "https://runner2.example.com", Reason: "not reachable"}},
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if got := string(doc["Failed"]); got != "30" {
		t.Errorf(`wire key "Failed" holds %s, want the failed-job count 30 (the fleet report must not take that key)`, got)
	}
	if _, ok := doc["MissingBackends"]; !ok {
		t.Errorf("fleet report missing from the reply: %s", raw)
	}

	var back StatsReply
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Total != 417 || back.Succeeded != 380 || back.Failed != 30 {
		t.Errorf("aggregate did not survive the round trip: %+v", back.JobStats)
	}
	if len(back.MissingBackends) != 1 || back.MissingBackends[0].Backend != "https://runner2.example.com" {
		t.Errorf("fleet report did not survive the round trip: %+v", back.MissingBackends)
	}
}

// A clean answer carries no report at all: every existing client sees the object
// it saw before this field existed.
func TestStatsReplyCleanFanOutIsTheOldShape(t *testing.T) {
	raw, err := json.Marshal(StatsReply{JobStats: JobStats{Total: 1}})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["MissingBackends"]; ok {
		t.Errorf("a clean answer advertises a report it has nothing in: %s", raw)
	}

	// The other direction: an old server's JobStats decodes into the reply with
	// no report, which is what lets a new client read a mixed-version fleet.
	var fromOld StatsReply
	if err := json.Unmarshal([]byte(`{"Total": 5, "Failed": 1}`), &fromOld); err != nil {
		t.Fatal(err)
	}
	if fromOld.Total != 5 || fromOld.Failed != 1 || fromOld.MissingBackends != nil {
		t.Errorf("old answer read wrong: %+v", fromOld)
	}
}
