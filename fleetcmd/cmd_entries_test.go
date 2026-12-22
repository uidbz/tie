package fleetcmd

import (
	"encoding/json"
	"strings"
	"testing"
)

const sampleImages = `[
 {"Name":"askbot:latest","IsService":true,"ServiceExternalPort":2035,"ServiceAutostart":true,"DeployKey":"sup3rsecret"},
 {"Name":"brabbrand-lab-it-support:latest","IsService":true,"ServiceExternalPort":0,"ServiceAutostart":true,"ServiceStartOnAccess":true,"DeployKey":"als0secret"},
 {"Name":"oldjob:latest","IsService":false}
]`

func TestEditEntriesPin(t *testing.T) {
	out, report, missing, err := editEntries([]byte(sampleImages), []string{"brabbrand-lab-it-support:latest"}, func(e map[string]any) (string, error) {
		old, _ := numField(e, "ServiceExternalPort")
		e["ServiceExternalPort"] = 2050
		return itoa(old) + "->2050", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Fatalf("missing: %v", missing)
	}
	if len(report) != 1 {
		t.Fatalf("report: %v", report)
	}
	var imgs []map[string]any
	if err := json.Unmarshal(out, &imgs); err != nil {
		t.Fatalf("output no longer parses: %v", err)
	}
	for _, e := range imgs {
		if e["Name"] == "brabbrand-lab-it-support:latest" {
			if p, _ := numField(e, "ServiceExternalPort"); p != 2050 {
				t.Fatalf("pin not applied: %v", e)
			}
		}
		// Every other field must survive untouched — DeployKey
		// included (the file must stay usable even though the tool
		// never prints it).
		if e["Name"] == "askbot:latest" {
			if e["DeployKey"] != "sup3rsecret" || mustNum(e, "ServiceExternalPort") != 2035 {
				t.Fatalf("collateral damage: %v", e)
			}
		}
	}
	if strings.Contains(string(out), "als0secret") == false {
		t.Fatal("keys must round-trip through the edit even though they are never printed")
	}
}

func TestEditEntriesMissing(t *testing.T) {
	_, _, missing, err := editEntries([]byte(sampleImages), []string{"nope:latest"}, func(e map[string]any) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != "nope:latest" {
		t.Fatalf("missing: %v", missing)
	}
}

func TestEditEntriesAutostartOff(t *testing.T) {
	out, _, _, err := editEntries([]byte(sampleImages), []string{"askbot:latest"}, func(e map[string]any) (string, error) {
		e["ServiceAutostart"] = false
		return "off", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var imgs []map[string]any
	json.Unmarshal(out, &imgs)
	for _, e := range imgs {
		if e["Name"] == "askbot:latest" && boolField(e, "ServiceAutostart") {
			t.Fatal("autostart not cleared")
		}
	}
}

func TestEditEntriesBadShape(t *testing.T) {
	if _, _, _, err := editEntries([]byte(`{"Nope":[]}`), []string{"x"}, func(e map[string]any) (string, error) { return "", nil }); err == nil {
		t.Fatal("unknown object shape must be rejected loudly, never silently mangled")
	}
}

func TestEditEntriesEnvelope(t *testing.T) {
	// v2.0.x deployed-images.json is {"Images":[...]} — the envelope
	// must round-trip, not collapse to a bare array.
	data := `{"Images":[{"Name":"x:latest","IsService":true,"ServiceExternalPort":0}]}`
	out, _, missing, err := editEntries([]byte(data), []string{"x:latest"}, func(e map[string]any) (string, error) {
		e["ServiceExternalPort"] = 2050
		return "pinned", nil
	})
	if err != nil || len(missing) != 0 {
		t.Fatalf("err=%v missing=%v", err, missing)
	}
	if !strings.Contains(string(out), `"Images"`) {
		t.Fatalf("envelope lost: %.120s", string(out))
	}
	imgs, _, err := decodeImages(out)
	if err != nil || mustNum(imgs[0], "ServiceExternalPort") != 2050 {
		t.Fatalf("round trip broken: %v %v", imgs, err)
	}
}

func TestPinConflictScan(t *testing.T) {
	var imgs []map[string]any
	if err := json.Unmarshal([]byte(sampleImages), &imgs); err != nil {
		t.Fatal(err)
	}
	// Same logic entriesPin runs before editing: a port already pinned
	// by another entry must be reported, not silently double-booked.
	conflict := ""
	for _, e := range imgs {
		n, _ := e["Name"].(string)
		if p, ok := numField(e, "ServiceExternalPort"); ok && p == 2035 && n != "brabbrand-lab-it-support:latest" {
			conflict = n
		}
	}
	if conflict != "askbot:latest" {
		t.Fatalf("conflict not detected: %q", conflict)
	}
}

func TestUnpinPortZero(t *testing.T) {
	// port 0 means "back to pool ports" and must survive the edit
	out, report, missing, err := editEntries([]byte(sampleImages), []string{"askbot:latest"}, func(e map[string]any) (string, error) {
		e["ServiceExternalPort"] = 0
		return "unpinned", nil
	})
	if err != nil || len(missing) != 0 || len(report) != 1 {
		t.Fatalf("err=%v missing=%v report=%v", err, missing, report)
	}
	imgs, _, err := decodeImages(out)
	if err != nil || mustNum(imgs[0], "ServiceExternalPort") != 0 {
		t.Fatalf("unpin not applied: %v", imgs[0])
	}
}

func TestFmtEntryHidesKeys(t *testing.T) {
	var imgs []map[string]any
	json.Unmarshal([]byte(sampleImages), &imgs)
	for _, e := range imgs {
		if strings.Contains(fmtEntry(e), "secret") {
			t.Fatal("fmtEntry must never print DeployKey")
		}
	}
}

func itoa(n int) string { return strings.TrimSpace(strings.Join([]string{jsonNum(n)}, "")) }

func jsonNum(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
