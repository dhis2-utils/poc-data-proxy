package trackerapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dhis2/facility-hub/internal/tracker"
)

// assignUIDs fills every UID a save leaves out, in every form a client nests or lists
// its objects, and nothing else (review O-07).
func TestAssignUIDs(t *testing.T) {
	for _, c := range []struct {
		name, path, body string
		missing          int
	}{
		{"nested", "/api/tracker?async=false", `{"trackedEntities":[{"enrollments":[{"events":[{"relationships":[{}]},{"event":""}],"relationships":[{}]}],"relationships":[{}]}]}`, 7},
		{"flat", "/api/tracker", `{"trackedEntities":[{}],"enrollments":[{"enrollment":null}],"events":[{}],"relationships":[{}]}`, 4},
		{"notes", "/api/tracker/", `{"events":[{"event":"AbcdefghijK","notes":[{"value":"x"},{"note":"AbcdefghijL","value":"y"}]}]}`, 1},
		{"a note request", "/api/tracker/events/AbcdefghijK/note", `{"value":"x"}`, 1},
		{"none missing", "/api/tracker", `{ "events": [{"event":"AbcdefghijK"}] }`, 0},
		{"a deletion", "/api/tracker?importStrategy=DELETE", `{"events":[{}]}`, 0},
		{"another request", "/api/tracker/ownership/transfer", `{"events":[{}]}`, 0},
		{"not JSON", "/api/tracker", `{"events":[{}]`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := string(assignUIDs(httptest.NewRequest("POST", c.path, nil), []byte(c.body)))
			if c.missing == 0 {
				if got != c.body {
					t.Errorf("changed to %s", got)
				}
				return
			}
			var p tracker.M
			if err := json.Unmarshal([]byte(got), &p); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			count := func() string { t.Error("a UID is still missing"); return "" }
			tracker.AssignUIDsWith(p, count)
			for _, w := range strings.FieldsFunc(got, func(r rune) bool { return strings.ContainsRune(`"{}[]:,`, r) }) {
				if tracker.ValidUID(w) && !strings.HasPrefix(w, "Abcdefghij") && w != "enrollments" {
					seen[w] = true
				}
			}
			if len(seen) != c.missing {
				t.Errorf("%d UIDs given, want %d: %s", len(seen), c.missing, got)
			}
		})
	}
	if got := string(assignUIDs(httptest.NewRequest("GET", "/api/tracker", nil), []byte(`{"events":[{}]}`))); got != `{"events":[{}]}` {
		t.Errorf("a read's body changed to %s", got)
	}
}

// Numbers pass to central as the client wrote them.
func TestAssignUIDsKeepsNumbers(t *testing.T) {
	got := assignUIDs(httptest.NewRequest("POST", "/api/tracker", nil),
		[]byte(`{"events":[{"dataValues":[{"dataElement":"DeWeight001","value":12345678901234567890}]}]}`))
	if !strings.Contains(string(got), `"value":12345678901234567890`) {
		t.Errorf("the number changed: %s", got)
	}
}

// filterPayload keeps only what central's report says it stored.
func TestFilterPayload(t *testing.T) {
	var p tracker.M
	json.Unmarshal([]byte(`{"trackedEntities":[{"trackedEntity":"PersonAAAA1","enrollments":[{"enrollment":"EnrolAAAAA1",
		"events":[{"event":"EventAAAAA1"},{"event":"EventAAAAA2"}]}]}]}`), &p)
	out := filterPayload(p, map[string]bool{"PersonAAAA1": true, "EnrolAAAAA1": true, "EventAAAAA2": true, "EventAAAAA1": false})
	var got []string
	for _, it := range tracker.Flatten(out) {
		got = append(got, it.UID)
	}
	if strings.Join(got, " ") != "PersonAAAA1 EnrolAAAAA1 EventAAAAA2" {
		t.Errorf("kept %v", got)
	}
}

func TestSplit(t *testing.T) {
	for path, want := range map[string][2]string{
		"/api/tracker":                          {"", ""},
		"/api/tracker/events":                   {"events", ""},
		"/api/tracker/events/EventAAAAA1":       {"events", "EventAAAAA1"},
		"/api/tracker/jobs/JobAAAAAAA1/report":  {"jobs", ""},
		"/api/tracker/events/EventAAAAA1/files": {"-", ""}, // central's alone
	} {
		if coll, uid := split(path); coll != want[0] || uid != want[1] {
			t.Errorf("%s: %q %q, want %q", path, coll, uid, want)
		}
	}
}

// A buffered answer reaches the client with its status, headers and body.
func TestBufferedResponse(t *testing.T) {
	b := newBufferedResponse()
	b.Header().Set("X-Hub-Mode", "local")
	http.Error(b, "not here", http.StatusNotFound)
	rec := httptest.NewRecorder()
	b.writeTo(rec)
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Hub-Mode") != "local" || !strings.Contains(rec.Body.String(), "not here") {
		t.Errorf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
}
