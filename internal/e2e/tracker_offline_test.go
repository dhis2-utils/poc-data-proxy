package e2e

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/store"
)

// Tracker offline through the hub's own API (review O-02, O-18 to O-20, O-37).

const trackedEntities = "/api/tracker/trackedEntities"

// offlineNurse is a hub that pulled the seeded facility and lost its connection, with
// nurse_a logged in.
func offlineNurse(t *testing.T) (*env, *client) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	return e, a
}

func jsonBody(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Offline, a clerk is not told of a program she may not read by the owners of a person,
// after a pull alone or after a colleague's online read, and the owner of the program
// she asks for is there (O-02).
func TestOwnersOfHiddenProgram(t *testing.T) {
	for _, c := range []struct{ name, without, reads string }{
		{"after a pull alone", fc.Program, fc.ProgramHIV},
		{"after a colleague's online read", fc.ProgramHIV, fc.Program},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			stages := map[string]bool{fc.Stage1: true, fc.Stage2: true, fc.StageHIV: true}
			e.central.Users["clerk_x"] = &fc.User{UID: "HubUsrClrkX", Username: "clerk_x", OrgUnits: []string{fc.Facility},
				ProgramRead: true, ProgramWrite: true, NoProgram: map[string]bool{c.without: true}, StageRead: stages, StageWrite: stages}
			e.central.Enrol("SeedTe00001", "HivEn000001", fc.ProgramHIV, nil)
			e.setup()
			a, b := e.web("nurse_a"), e.web("clerk_x")
			a.login()
			b.login()
			e.sync()
			a.json("GET", trackedEntities+"/SeedTe00001?program="+c.without+"&fields=*", nil, 200)
			e.offline()
			const fields = "&fields=trackedEntity,programOwners[orgUnit,program],enrollments[program]"
			for _, p := range []string{
				trackedEntities + "?program=" + c.reads + "&orgUnits=" + fc.Facility + fields,
				trackedEntities + "/SeedTe00001?program=" + c.reads + fields,
				trackedEntities + "/SeedTe00001?" + fields[1:],
			} {
				st, body := b.do("GET", p, nil)
				if st != 200 || strings.Contains(string(body), c.without) {
					t.Errorf("%s: %d %s names program %s, which she may not read", p, st, body, c.without)
				}
				if !strings.Contains(string(body), `"programOwners":[{"orgUnit":"`+fc.Facility+`","program":"`+c.reads+`"}]`) {
					t.Errorf("%s: the owner in %s is missing: %s", p, c.reads, body)
				}
			}
		})
	}
}

// A person registered offline with the national ID under the enrollment is found by it,
// and a second person with the ID of either copy is refused (O-18).
func TestEnrollmentAttributesOffline(t *testing.T) {
	_, a := offlineNurse(t)
	register := func(te, en, nat string) (int, []byte) {
		return a.do("POST", postSync, jsonBody(t, `{"trackedEntities":[{"trackedEntity":"`+te+`","trackedEntityType":"`+fc.TET+`","orgUnit":"`+fc.Facility+`",
		"attributes":[{"attribute":"`+fc.AttrFirstName+`","value":"Mary"}],
		"enrollments":[{"enrollment":"`+en+`","program":"`+fc.Program+`","orgUnit":"`+fc.Facility+`","enrolledAt":"2026-10-20","occurredAt":"2026-10-20","status":"ACTIVE",
		"attributes":[{"attribute":"`+fc.AttrNationalI+`","value":"`+nat+`"}]}]}]}`))
	}
	if st, body := register("MaTe0000001", "MaEn0000001", "NAT-5555"); st != 200 {
		t.Fatalf("registration: %d %s", st, body)
	}
	_, body := a.do("GET", trackedEntities+"?program="+fc.Program+"&orgUnits="+fc.Facility+"&fields=trackedEntity&filter="+fc.AttrNationalI+":eq:NAT-5555", nil)
	if !strings.Contains(string(body), "MaTe0000001") {
		t.Errorf("not found by the national ID: %s", body)
	}
	for _, c := range []struct{ te, en, nat string }{
		{"MbTe0000001", "MbEn0000001", "NAT-5555"}, // the person just registered
		{"McTe0000001", "McEn0000001", "NAT-0001"}, // a person pulled from central
	} {
		if st, body := register(c.te, c.en, c.nat); st != 409 || !strings.Contains(string(body), "E1064") {
			t.Errorf("a second person with %s: %d %.300s, want E1064", c.nat, st, body)
		}
	}
}

// An enrollment sent alone with a new national ID is refused and discarded: the person
// has central's ID again, in searches and the unique check, though nothing changed on
// central to bring them with a pull (O-18).
func TestDiscardTakesBackEnrollmentAttributes(t *testing.T) {
	for _, c := range []struct{ name, enrollment string }{
		{"an enrollment central has", "CentralEn83"},
		{"a new enrollment", "NewEn000083"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.central.ClockSkew = -72 * time.Hour // the person last changed before every pull's cut-off
			e.central.Seed("CentralTe83", "CentralEn83", "Kept", "NAT-8383", nil)
			e.central.ClockSkew = 0
			e.setup()
			a := e.web("nurse_a")
			a.login()
			e.sync()
			e.offline()
			a.json("POST", postSync, jsonBody(t, `{"enrollments":[{"enrollment":"`+c.enrollment+`","trackedEntity":"CentralTe83","program":"`+fc.Program+
				`","orgUnit":"`+fc.Facility+`","enrolledAt":"2026-10-20","occurredAt":"2026-10-20","status":"`+
				map[bool]string{true: "ACTIVE", false: "COMPLETED"}[c.enrollment == "CentralEn83"]+`",
				"attributes":[{"attribute":"`+fc.AttrNationalI+`","value":"NAT-9999"}]}]}`), 200)
			e.online()
			e.central.Users["nurse_a"].ProgramWrite = false
			e.sync()
			g := groupWith(e, "E1091")
			if g == nil {
				t.Fatalf("not refused: %v", refusedGroups(e))
			}
			discardInstruction(e, "d-attr", g, "")
			e.sync()
			e.central.Users["nurse_a"].ProgramWrite = true
			e.sync()
			if n := e.app.Hub.Store.CountIssues(); n != 0 {
				t.Fatalf("%d issues left after the discard", n)
			}
			if p := fmt.Sprint(e.app.Hub.Index.Full(e.app.Hub.Index.Get("CentralTe83"))); !strings.Contains(p, "NAT-8383") || strings.Contains(p, "NAT-9999") {
				t.Errorf("the person's copy after the discard: %s", p)
			}
			e.offline()
			for id, want := range map[string]bool{"NAT-8383": true, "NAT-9999": false} {
				_, body := a.do("GET", trackedEntities+"?program="+fc.Program+"&orgUnits="+fc.Facility+"&fields=trackedEntity&filter="+fc.AttrNationalI+":eq:"+id, nil)
				if found := strings.Contains(string(body), "CentralTe83"); found != want {
					t.Errorf("found by %s: %v, want %v", id, found, want)
				}
			}
			a.json("POST", postSync, newPatient("HolderTe001", "HolderEn001", "Holder", "NAT-9999", nil), 200)
		})
	}
}

// Where central does not show the person, their values cannot be taken back, and the
// enrollment stays refused, with the reason (O-18).
func TestDiscardKeepsEnrollmentOfHiddenPerson(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("CentralTe83", "CentralEn83", "Kept", "NAT-8383", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	a.json("POST", postSync, jsonBody(t, `{"enrollments":[{"enrollment":"NewEn000083","trackedEntity":"CentralTe83","program":"`+fc.Program+
		`","orgUnit":"`+fc.Facility+`","enrolledAt":"2026-10-20","occurredAt":"2026-10-20","status":"COMPLETED",
		"attributes":[{"attribute":"`+fc.AttrNationalI+`","value":"NAT-9999"}]}]}`), 200)
	e.online()
	e.central.Users["nurse_a"].ProgramWrite = false
	e.sync()
	g := groupWith(e, "E1091")
	if g == nil {
		t.Fatalf("not refused: %v", refusedGroups(e))
	}
	e.central.Hide("CentralTe83")
	discardInstruction(e, "d-hidden", g, "")
	e.sync()
	if o := e.app.Hub.Index.Get("NewEn000083"); o == nil || o.Deleted || o.SyncState != store.SyncRejected {
		t.Errorf("the enrollment after the discard: %+v, want kept refused", o)
	}
	if why := e.app.Hub.Store.Meta("retries_not_applied"); !strings.Contains(why, "central does not show its person to nurse_a") {
		t.Errorf("reason given: %s", why)
	}
}

// Capture web names an event's category options, not their combination (O-19).
func TestCategoryOptionsOffline(t *testing.T) {
	_, a := offlineNurse(t)
	ev := func(uid, combo string) map[string]any {
		return jsonBody(t, `{"events":[{"event":"`+uid+`","program":"`+fc.EventDonorProgram+`","programStage":"`+fc.EventDonorStage+`","orgUnit":"`+
			fc.Facility+`","occurredAt":"2026-10-20","status":"ACTIVE","dataValues":[]`+combo+`}]}`)
	}
	a.json("POST", postSync, ev("CoEv0000001", `,"attributeCategoryOptions":"`+fc.AggDonorOptA+`"`), 200)
	got := a.json("GET", "/api/tracker/events/CoEv0000001?fields=attributeOptionCombo,attributeCategoryOptions", nil, 200)
	if got["attributeOptionCombo"] != fc.AggDonorAOCA || got["attributeCategoryOptions"] != fc.AggDonorOptA {
		t.Errorf("stored combination %v", got)
	}
	a.json("POST", postSync, ev("CoEv0000002", `,"attributeOptionCombo":"`+fc.AggDonorAOCA+`","attributeCategoryOptions":"`+fc.AggDonorOptA+`"`), 200)
	for combo, code := range map[string]string{
		"": "E1055",
		`,"attributeOptionCombo":"` + fc.AggDonorAOCA + `","attributeCategoryOptions":"` + fc.AggDonorOptB + `"`: "E1117",
		`,"attributeCategoryOptions":"NoSuchOpt01"`:                                                              "E1117",
		`,"attributeCategoryOptions":"` + fc.AggDonorOptA + `,` + fc.AggDonorOptB + `"`:                          "E1117",
	} {
		if rep := a.json("POST", postSync, ev("CoEv0000003", combo), 409); !slices.Contains(errorCodes(rep), code) {
			t.Errorf("%s: %v, want %s", combo, errorCodes(rep), code)
		}
	}
}

// An attribute cleared offline has no value: only the null filter finds it (O-20).
func TestClearedAttributeOffline(t *testing.T) {
	_, a := offlineNurse(t)
	a.json("POST", postSync, jsonBody(t, `{"trackedEntities":[{"trackedEntity":"SeedTe00001","trackedEntityType":"`+fc.TET+`","orgUnit":"`+fc.Facility+`",
		"attributes":[{"attribute":"`+fc.AttrNationalI+`","value":null}]}]}`), 200)
	for _, f := range []string{"null", "!null", "ne:X", "nlike:X", "like:nil", "eq:<nil>"} {
		_, body := a.do("GET", trackedEntities+"?program="+fc.Program+"&orgUnits="+fc.Facility+"&fields=trackedEntity&filter="+url.QueryEscape(fc.AttrNationalI+":"+f), nil)
		if found := strings.Contains(string(body), "SeedTe00001"); found != (f == "null") {
			t.Errorf("filter %s: found=%v", f, found)
		}
	}
}

// A save with a field of the wrong type is refused and nothing of it stored, and lists
// go on working (O-37, the rest of R-02).
func TestWrongTypesRefusedOffline(t *testing.T) {
	e, a := offlineNurse(t)
	ev := func(extra string) string {
		return `{"events":[{"event":"WtEv0000001","enrollment":"SeedEn00001","program":"` + fc.Program + `","programStage":"` + fc.Stage1 +
			`","orgUnit":"` + fc.Facility + `","occurredAt":"2026-10-20"` + extra + `}]}`
	}
	for _, p := range []string{ev(`,"dataValues":"x"`), ev(`,"dataValues":[1,null]`), ev(`,"notes":5`), ev(`,"status":{"a":1}`), ev(`,"status":"BOGUS"`),
		ev(`,"geometry":{"type":"Point","coordinates":[1e999,2]}`), ev(`,"madeUp":1e999`), // no float64 holds it: the push failed on it, unseen
		`{"trackedEntities":{"a":1}}`,
		`{"trackedEntities":[{"trackedEntity":"WtTe0000001","trackedEntityType":"` + fc.TET + `","orgUnit":"` + fc.Facility + `","geometry":"here"}]}`} {
		if st, body := a.do("POST", postSync, json.RawMessage(p)); st != 400 {
			t.Errorf("%s: %d %.200s, want 400", p, st, body)
		}
	}
	for _, uid := range []string{"WtEv0000001", "WtTe0000001"} {
		if e.app.Hub.Index.Get(uid) != nil {
			t.Errorf("%s was stored", uid)
		}
	}
}
