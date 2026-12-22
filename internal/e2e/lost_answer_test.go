package e2e

import (
	"slices"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// saveWithoutUIDs is a save as an app sends it, with objects that have no UID, and what
// it must make on central: one object more of each of these UID fields.
type saveWithoutUIDs struct {
	name    string
	payload map[string]any
	makes   []string
}

func savesWithoutUIDs() []saveWithoutUIDs {
	without := func(o any, key string) map[string]any { m := o.(map[string]any); delete(m, key); return m }
	first := func(p map[string]any, coll string) map[string]any { return p[coll].([]any)[0].(map[string]any) }

	visit := event("", "SeedEn00001", fc.Stage1)
	without(first(visit, "events"), "event")
	first(visit, "events")["notes"] = []any{map[string]any{"value": "a note without a UID"}}

	registration := newPatient("LostTe00001", "", "Lost", "NAT-6161", map[string]string{"": fc.Stage1})
	enr := without(first(first(registration, "trackedEntities"), "enrollments"), "enrollment")
	without(first(enr, "events"), "event")

	flat := newPatient("LostTe00002", "", "Flat", "NAT-6162", nil)
	person := first(flat, "trackedEntities")
	flatEnr := without(first(person, "enrollments"), "enrollment")
	flatEnr["trackedEntity"] = "LostTe00002"
	flat["enrollments"] = []any{flatEnr}
	delete(person, "enrollments")

	return []saveWithoutUIDs{
		{"a visit with a note", visit, []string{"event"}},
		{"an event program's event", map[string]any{"events": []any{map[string]any{"program": fc.EventProgram, "programStage": fc.EventStage,
			"orgUnit": fc.Facility, "occurredAt": "2026-12-20", "status": "COMPLETED"}}}, []string{"event"}},
		{"a registration, nested", registration, []string{"trackedEntity", "enrollment", "event"}},
		{"a registration, flat", flat, []string{"trackedEntity", "enrollment"}},
	}
}

// made are central's objects that were not there before, by the name of their UID field.
func (e *env) made(before []string) map[string][]string {
	out := map[string][]string{}
	for _, u := range e.central.Order() {
		if slices.Contains(before, u) {
			continue
		}
		o := e.central.Object(u)
		for _, key := range []string{"event", "enrollment", "trackedEntity"} {
			if o[key] == u {
				out[key] = append(out[key], u)
				break
			}
		}
	}
	return out
}

// reported are the UIDs an import report gives as created.
func reported(rep map[string]any) []string {
	var out []string
	bundle, _ := rep["bundleReport"].(map[string]any)
	types, _ := bundle["typeReportMap"].(map[string]any)
	for _, t := range types {
		m, _ := t.(map[string]any)
		out = append(out, uids(m["objectReports"], "uid")...)
	}
	return out
}

// A save passed to central, whose answer is lost after central stored it, is kept by
// the hub and sent again. Objects the app sent without a UID have the same one both
// times, so central ends up with one of each, and the UIDs the app was told are
// central's (review O-07).
func TestSaveWithoutUIDsAfterLostAnswerIsMadeOnce(t *testing.T) {
	for _, c := range savesWithoutUIDs() {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			a := e.web("nurse_a")
			a.login()
			e.sync()
			before := e.central.Order()
			e.central.CutResponse = map[string]int{"POST /api/tracker": 1}
			rep := a.json("POST", postSync, c.payload, 200)
			e.online()
			e.sync()
			e.sync()
			made := e.made(before)
			for _, key := range c.makes {
				if len(made[key]) != 1 {
					t.Errorf("one save made %d of %s on central", len(made[key]), key)
					continue
				}
				if !slices.Contains(reported(rep), made[key][0]) {
					t.Errorf("central's %s %s is not in the report the app got: %v", key, made[key][0], reported(rep))
				}
				if notes, _ := e.central.Object(made[key][0])["notes"].([]any); len(notes) > 1 {
					t.Errorf("one note was added %d times", len(notes))
				}
			}
			if n := e.app.Hub.Store.CountIssues(); n > 0 {
				t.Errorf("%d saves refused", n)
			}
		})
	}
}

// When central's answer arrives, its report names the UIDs the hub gave, and the hub
// holds the same objects at once, before the next pull.
func TestOnlineSaveWithoutUIDsIsHeldAsCentralReportsIt(t *testing.T) {
	for _, c := range savesWithoutUIDs() {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			a := e.web("nurse_a")
			a.login()
			e.sync()
			before := e.central.Order()
			rep := a.json("POST", postSync, c.payload, 200)
			made := e.made(before)
			for _, key := range c.makes {
				if len(made[key]) != 1 || !slices.Contains(reported(rep), made[key][0]) {
					t.Fatalf("%s: central made %v, its report names %v", key, made[key], reported(rep))
				}
				if e.app.Hub.Index.Get(made[key][0]) == nil {
					t.Errorf("the hub does not hold the new %s", key)
				}
			}
		})
	}
}

// A visit entered offline, under the enrollment of a registration whose answer was
// lost, reaches central: the hub knows the enrollment by central's UID (review O-07).
func TestVisitAfterLostRegistrationAnswer(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	p := newPatient("LostTe00003", "", "Lost", "NAT-6163", nil)
	delete(p["trackedEntities"].([]any)[0].(map[string]any)["enrollments"].([]any)[0].(map[string]any), "enrollment")
	e.central.CutResponse = map[string]int{"POST /api/tracker": 1}
	a.json("POST", postSync, p, 200)
	enrs := e.app.Hub.Index.EnrollmentsOf("LostTe00003")
	if len(enrs) != 1 {
		t.Fatalf("%d enrollments on the hub, want 1", len(enrs))
	}
	e.offline()
	a.json("POST", postSync, event("LostEv00001", enrs[0].UID, fc.Stage1), 200)
	e.online()
	e.sync()
	e.sync()
	if e.central.Object("LostEv00001") == nil || e.app.Hub.Store.CountIssues() > 0 {
		t.Errorf("the visit did not reach central; %d refusals", e.app.Hub.Store.CountIssues())
	}
}

// Capture's request that adds a note, without a note UID and with its answer lost, adds
// one note.
func TestNoteWithoutUIDAfterLostAnswerIsAddedOnce(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("LostTe00004", "LostEn00004", "Nora", "NAT-6164", map[string]string{"LostEv00004": fc.Stage1})
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	path := "/api/tracker/events/LostEv00004/note"
	e.central.CutResponse = map[string]int{"POST " + path: 1}
	rep := a.json("POST", path, map[string]any{"value": "seen today"}, 200)
	e.online()
	e.sync()
	notes, _ := e.central.Object("LostEv00004")["notes"].([]any)
	if len(notes) != 1 || notes[0].(map[string]any)["note"] != rep["note"] {
		t.Errorf("central holds notes %v, the app was told %v", notes, rep["note"])
	}
}
