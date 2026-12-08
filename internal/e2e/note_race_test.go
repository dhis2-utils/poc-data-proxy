package e2e

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// A note and an offline import of the same event, saved at the same time, both stay
// on the hub's copy: neither write is built on a copy the other has since changed.
func TestNoteAndImportOfOneEventAtOnce(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("RcTe0000001", "RcEn0000001", "Rita", "NAT-7001", map[string]string{"RcEv0000001": fc.Stage1})
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()

	note := func(i int) {
		a.json("POST", "/api/tracker/events/RcEv0000001/note", map[string]any{"note": fmt.Sprintf("RcNote%05d", i), "value": "round"}, 200)
	}
	weigh := func(value string) {
		ev := event("RcEv0000001", "RcEn0000001", fc.Stage1)
		ev["events"].([]any)[0].(map[string]any)["dataValues"] = []any{map[string]any{"dataElement": "DeWeight001", "value": value}}
		b.json("POST", "/api/tracker?async=false", ev, 200)
	}
	check := func(round, wantNotes int, value string) {
		t.Helper()
		got := a.json("GET", "/api/tracker/events/RcEv0000001?fields=notes,dataValues", nil, 200)
		notes := uids(got["notes"], "note")
		var values []string
		dvs, _ := got["dataValues"].([]any)
		for _, dv := range dvs {
			values = append(values, fmt.Sprint(dv.(map[string]any)["value"]))
		}
		if len(notes) != wantNotes || !slices.Equal(values, []string{value}) {
			t.Fatalf("round %d: the hub's event has notes %v and values %v; want %d notes and value %s", round, notes, values, wantNotes, value)
		}
	}
	// One after the other, both stay: what the rounds below check holds without a race.
	weigh("58")
	note(0)
	weigh("59")
	check(0, 1, "59")

	const rounds = 40
	for i := 1; i <= rounds; i++ {
		value := fmt.Sprint(60 + i)
		var wg sync.WaitGroup
		wg.Go(func() { note(i) })
		wg.Go(func() { weigh(value) })
		wg.Wait()
		check(i, i+1, value)
	}
}

// A note and a later offline import of the same event both reach central, and the next
// pull keeps the note on the hub: central keeps a record's notes when the record is
// updated (checked on 2.42.7.1 and 2.43.2.1, 2 December 2026).
func TestNoteSurvivesALaterImportOfItsEvent(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("RcTe0000002", "RcEn0000002", "Rose", "NAT-7002", map[string]string{"RcEv0000002": fc.Stage1})
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()

	e.offline()
	a.json("POST", "/api/tracker/events/RcEv0000002/note", map[string]any{"note": "RcNote10001", "value": "seen"}, 200)
	ev := event("RcEv0000002", "RcEn0000002", fc.Stage1)
	ev["events"].([]any)[0].(map[string]any)["dataValues"] = []any{map[string]any{"dataElement": "DeWeight001", "value": "61"}}
	a.json("POST", "/api/tracker?async=false", ev, 200)
	e.online()
	e.sync()
	e.sync()

	if got := uids(e.central.Object("RcEv0000002")["notes"], "note"); !slices.Equal(got, []string{"RcNote10001"}) {
		t.Errorf("central's event has notes %v, want RcNote10001", got)
	}
	e.offline()
	if got := uids(a.json("GET", "/api/tracker/events/RcEv0000002?fields=notes", nil, 200)["notes"], "note"); !slices.Equal(got, []string{"RcNote10001"}) {
		t.Errorf("after the pull the hub's event has notes %v, want RcNote10001", got)
	}
}
