package e2e

import (
	"strings"
	"testing"

	"github.com/dhis2/facility-hub/internal/core"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// A relationship between two persons, entered offline: the hub checks its type against
// the types central lists (E4006 otherwise), keeps it, serves it, and pushes it.
func TestOfflineRelationship(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync() // the user's access list, with central's relationship types
	e.offline()
	a.json("POST", postSync, newPatient("RelTe000001", "RelEn000001", "Index", "NAT-8101", nil), 200)
	a.json("POST", postSync, newPatient("RelTe000002", "RelEn000002", "Contact", "NAT-8102", nil), 200)
	te := func(uid string) map[string]any {
		return map[string]any{"trackedEntity": map[string]any{"trackedEntity": uid}}
	}
	rel := map[string]any{"relationships": []any{map[string]any{"relationship": "RelRel00001", "relationshipType": fc.RelType,
		"from": te("RelTe000001"), "to": te("RelTe000002")}}}
	if rep := a.json("POST", postSync, rel, 200); rep["status"] != "OK" {
		t.Fatalf("offline relationship: %v", rep)
	}
	got := a.json("GET", "/api/tracker/relationships?trackedEntity=RelTe000001", nil, 200)
	if ids := uids(got["relationships"], "relationship"); !contains(ids, "RelRel00001") {
		t.Fatalf("relationships offline: %v", got)
	}
	e.online()
	e.sync()
	r := e.central.Object("RelRel00001")
	if r == nil || r["relationshipType"] != fc.RelType {
		t.Fatalf("relationship on central: %v", r)
	}
}

// A relationship entered offline with a person whose registration central refuses is
// blocked by that person. When the author fixes the person and saves it online, the
// blocked relationship is sent again, as the person's blocked enrollments and events
// are: a relationship is blocked by either of its ends (GLOSSARY.md, "Blocked change").
func TestFixedPersonReleasesBlockedRelationship(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync() // the user's access list, with central's relationship types
	e.central.Seed("CentralTe86", "CentralEn86", "Other", "NAT-8686", nil)
	person := func(te, first, nat string) map[string]any {
		return map[string]any{"trackedEntities": []any{map[string]any{"trackedEntity": te, "trackedEntityType": fc.TET,
			"orgUnit": fc.Facility, "attributes": []any{map[string]any{"attribute": fc.AttrFirstName, "value": first},
				map[string]any{"attribute": fc.AttrNationalI, "value": nat}}}}}
	}
	te := func(uid string) map[string]any {
		return map[string]any{"trackedEntity": map[string]any{"trackedEntity": uid}}
	}
	e.offline()
	a.json("POST", postSync, person("RelTe000086", "Index", "NAT-8686"), 200) // E1064 at push
	a.json("POST", postSync, person("RelTe000087", "Contact", "NAT-8787"), 200)
	a.json("POST", postSync, map[string]any{"relationships": []any{map[string]any{"relationship": "RelRel00086",
		"relationshipType": fc.RelType, "from": te("RelTe000086"), "to": te("RelTe000087")}}}, 200)
	e.online()
	e.sync()
	if e.central.Object("RelTe000086") != nil || e.central.Object("RelRel00086") != nil {
		t.Fatal("the refused person, or the relationship it blocks, reached central")
	}
	if e.central.Object("RelTe000087") == nil {
		t.Fatal("the other person did not reach central")
	}

	// Fixed by the author and saved online: central takes the person, and the
	// relationship that waited for it is sent at the next push.
	a.json("POST", "/api/tracker?async=false", person("RelTe000086", "Index", "NAT-8688"), 200)
	e.sync()
	if e.central.Object("RelTe000086") == nil {
		t.Fatal("the fixed person did not reach central")
	}
	if e.central.Object("RelRel00086") == nil {
		t.Error("the relationship blocked by the fixed person was not sent again")
	}
	if n := e.app.Hub.Store.CountIssues(); n != 0 {
		t.Errorf("%d issues stay open after the fix", n)
	}
}

// Offline, a clerk without access to the HIV program sees nothing of it on the persons
// at a relationship's ends after a colleague with access read the same relationship:
// the hub keeps one copy, with the ends as central gave them to the last reader.
func TestRelationshipEndsOfHiddenProgram(t *testing.T) {
	e := newEnv(t)
	stages := map[string]bool{fc.Stage1: true, fc.Stage2: true, fc.StageHIV: true}
	e.central.Users["clerk_x"] = &fc.User{UID: "HubUsrClrkX", Username: "clerk_x", OrgUnits: []string{fc.Facility},
		ProgramRead: true, ProgramWrite: true, NoProgram: map[string]bool{fc.ProgramHIV: true}, StageRead: stages, StageWrite: stages}
	e.central.Enrol("SeedTe00001", "HivEn000001", fc.ProgramHIV, nil)
	e.setup()
	a, b := e.web("nurse_a"), e.web("clerk_x")
	a.login()
	b.login()
	e.sync()
	first := tracker.M{"attribute": fc.AttrFirstName, "value": "Sia"}
	hiv := tracker.M{"attribute": fc.AttrHIVID, "value": "HIV-SECRET"}
	enrollment := func(uid, program string, attrs ...any) tracker.M {
		return tracker.M{"enrollment": uid, "trackedEntity": "SeedTe00001", "program": program, "attributes": attrs}
	}
	// What central gives each of them: the clerk the TB program only.
	answer := func(attrs, enrollments []any) tracker.M {
		return tracker.M{"relationships": []any{tracker.M{"relationship": "EndsRel0001", "relationshipType": fc.RelType,
			"updatedAt": "2026-11-01T00:00:00.000",
			"from": tracker.M{"trackedEntity": tracker.M{"trackedEntity": "SeedTe00001", "trackedEntityType": fc.TET,
				"attributes": attrs, "enrollments": enrollments}},
			"to": tracker.M{"trackedEntity": tracker.M{"trackedEntity": "SeedTe00002", "trackedEntityType": fc.TET}}}}}
	}
	tb := enrollment("SeedEn00001", fc.Program, first)
	for _, r := range []struct {
		user string
		ans  tracker.M
	}{
		{"clerk_x", answer([]any{first}, []any{tb})},
		{"nurse_a", answer([]any{first, hiv}, []any{enrollment("SeedEn00001", fc.Program, first, hiv), enrollment("HivEn000001", fc.ProgramHIV, first, hiv)})},
	} {
		u, err := e.app.Hub.Store.UserByName(r.user)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.app.Hub.StoreCentral(u.ID, r.ans, core.Answer{From: core.Read}); err != nil {
			t.Fatal(err)
		}
	}
	e.offline()
	for _, p := range []string{
		"/api/tracker/relationships/EndsRel0001?fields=*",
		"/api/tracker/relationships?trackedEntity=SeedTe00001&fields=*",
		trackedEntities + "/SeedTe00001?fields=*,relationships[*]",
		trackedEntities + "/SeedTe00001?program=" + fc.Program + "&fields=*,relationships[*]",
		trackedEntities + "?program=" + fc.Program + "&orgUnits=" + fc.Facility + "&fields=relationships[*]",
	} {
		st, body := b.do("GET", p, nil)
		if s := string(body); st != 200 || !strings.Contains(s, "EndsRel0001") || !strings.Contains(s, "SeedEn00001") {
			t.Errorf("clerk, %s: %d %s lacks the relationship or the TB enrollment at its end", p, st, s)
		} else if strings.Contains(s, "HIV-SECRET") || strings.Contains(s, "HivEn000001") || strings.Contains(s, fc.ProgramHIV) {
			t.Errorf("clerk, %s shows the HIV program: %s", p, s)
		}
		if st, body := a.do("GET", p, nil); st != 200 || !strings.Contains(string(body), "HIV-SECRET") || !strings.Contains(string(body), "HivEn000001") {
			t.Errorf("nurse, %s: %d %s lacks the HIV program she may read", p, st, body)
		}
	}
}
