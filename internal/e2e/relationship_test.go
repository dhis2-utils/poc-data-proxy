package e2e

import (
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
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
