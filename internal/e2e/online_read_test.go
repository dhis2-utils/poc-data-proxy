package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/dhis2/facility-hub/internal/core"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// A value cleared on central is gone from the hub's copy once the hub has seen
// central's version: an online read through the hub, then the next pull. Central
// leaves a cleared value out of its answer (checked on 2.42.7.1 and 2.43.2.1, 2 December
// 2026), so a copy that keeps it, with central's updatedAt, is not central's version.
func TestOnlineReadDropsValuesClearedOnCentral(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("OrTe0000001", "OrEn0000001", "Olga", "NAT-7201", map[string]string{"OrEv0000001": fc.Stage1})
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	ev := event("OrEv0000001", "OrEn0000001", fc.Stage1)
	ev["events"].([]any)[0].(map[string]any)["dataValues"] = []any{map[string]any{"dataElement": "DeWeight001", "value": "70"}}
	a.json("POST", "/api/tracker?async=false", ev, 200)
	e.sync()

	// Someone clears the weight and the national ID on central, not through the hub.
	onCentral := func(payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", e.cSrv.URL+"/api/tracker?async=false", bytes.NewReader(b))
		req.SetBasicAuth("nurse_b", fc.Password)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("write on central: %v %v", err, res)
		}
		res.Body.Close()
	}
	cleared := event("OrEv0000001", "OrEn0000001", fc.Stage1)
	cleared["events"].([]any)[0].(map[string]any)["dataValues"] = []any{} // as central answers after a clear
	onCentral(cleared)
	onCentral(map[string]any{"trackedEntities": []any{map[string]any{"trackedEntity": "OrTe0000001", "trackedEntityType": fc.TET,
		"orgUnit": fc.Facility, "attributes": []any{map[string]any{"attribute": fc.AttrNationalI, "value": nil}}}}}) // a null value clears it

	// The nurse opens the record online, then the next pull runs.
	a.json("GET", "/api/tracker/events/OrEv0000001?fields=*", nil, 200)
	a.json("GET", "/api/tracker/trackedEntities/OrTe0000001?program="+fc.Program+"&fields=*", nil, 200)
	e.sync()

	e.offline()
	got := a.json("GET", "/api/tracker/events/OrEv0000001?fields=dataValues", nil, 200)
	if dvs, _ := got["dataValues"].([]any); len(dvs) != 0 {
		t.Errorf("offline, the event still has %v, cleared on central", dvs)
	}
	te := a.json("GET", "/api/tracker/trackedEntities/OrTe0000001?program="+fc.Program+"&fields=attributes", nil, 200)
	if slices.Contains(uids(te["attributes"], "attribute"), fc.AttrNationalI) {
		t.Errorf("offline, the person still has the national ID cleared on central: %v", te["attributes"])
	}
}

// An online read that names no program returns only the attributes of the person's type
// (checked on 2.43). The program's attributes it leaves out are not cleared: the person
// is still found by them offline, and their unique national ID stays taken (review O-17).
func TestReadWithoutProgramKeepsPersonSearchable(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	a.json("GET", "/api/tracker/trackedEntities/SeedTe00001?fields=*", nil, 200)
	a.json("GET", "/api/tracker/trackedEntities?trackedEntityType="+fc.TET+"&orgUnits="+fc.Facility, nil, 200)
	e.offline()
	got := a.json("GET", "/api/tracker/trackedEntities?program="+fc.Program+"&orgUnits="+fc.Facility+
		"&filter="+fc.AttrNationalI+":eq:NAT-0001", nil, 200)
	if found := uids(got["trackedEntities"], "trackedEntity"); !slices.Contains(found, "SeedTe00001") {
		t.Errorf("a search by national ID finds %v", found)
	}
	if st, _ := a.do("POST", postSync, newPatient("DupTe000001", "DupEn000001", "Dup", "NAT-0001", nil)); st != 409 {
		t.Errorf("a second person with the same national ID: %d, want 409", st)
	}
}

// An online read that asks for part of each data value does not become everyone's
// copy: a colleague still sees the values offline (review O-37).
func TestNarrowReadIsNotEveryonesCopy(t *testing.T) {
	for _, fields := range []string{"event,dataValues[dataElement]", "event,dataValues[value]", "event,dataValues[dataElement,createdAt]"} {
		t.Run(fields, func(t *testing.T) {
			e := newEnv(t)
			e.central.Seed("NarTe000001", "NarEn000001", "Nara", "NAT-7203", map[string]string{"NarEv000001": fc.Stage1})
			e.setup()
			a, b := e.web("nurse_a"), e.web("nurse_b")
			a.login()
			b.login()
			ev := event("NarEv000001", "NarEn000001", fc.Stage1)
			ev["events"].([]any)[0].(map[string]any)["dataValues"] = []any{map[string]any{"dataElement": "DeWeight001", "value": "70"}}
			a.json("POST", postSync, ev, 200)
			e.sync()
			e.central.HonourFields = true
			b.json("GET", "/api/tracker/events/NarEv000001?fields="+fields, nil, 200)
			e.offline()
			got := a.json("GET", "/api/tracker/events/NarEv000001?fields=dataValues", nil, 200)
			if vals := uids(got["dataValues"], "value"); len(vals) != 1 || vals[0] != "70" ||
				uids(got["dataValues"], "dataElement")[0] != "DeWeight001" {
				t.Errorf("offline the event holds %v", got["dataValues"])
			}
		})
	}
}

// Central names only the program asked for in a person's programOwners. The hub keeps
// what it knows of the others: after pulls of two programs, and a read of one, it holds
// the owner in each (review O-02).
func TestProgramOwnersOfEveryProgramAreKept(t *testing.T) {
	e := newEnv(t)
	e.central.Enrol("SeedTe00001", "OwnHivEn001", fc.ProgramHIV, nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	owners := func(when string) {
		t.Helper()
		o := e.app.Hub.Index.Get("SeedTe00001")
		for _, p := range []string{fc.Program, fc.ProgramHIV} {
			if got := tracker.ProgramOwner(o, p); got != fc.Facility {
				t.Errorf("%s, the owner in %s is %q, want the facility", when, p, got)
			}
		}
	}
	e.sync()
	owners("after the pulls")
	for _, p := range []string{fc.ProgramHIV, fc.Program} {
		a.json("GET", "/api/tracker/trackedEntities/SeedTe00001?program="+p+"&fields=*", nil, 200)
		owners("after a read of " + p)
	}
}

// A colleague with another interface language reads the names of a person's attributes,
// not their values: the person is still found by them offline (review O-37).
func TestReadOfTranslatedNamesKeepsPersonSearchable(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	h := e.app.Hub
	u, err := h.Store.UserByName("nurse_a")
	if err != nil {
		t.Fatal(err)
	}
	person := func(attr tracker.M) tracker.M {
		return tracker.M{"trackedEntities": []any{tracker.M{"trackedEntity": "SeedTe00001", "orgUnit": fc.Facility, "attributes": []any{attr}}}}
	}
	for _, s := range []struct {
		attr tracker.M
		from core.From
	}{
		{tracker.M{"attribute": fc.AttrNationalI, "value": "NAT-0001", "displayName": "National ID"}, core.Pulled},
		{tracker.M{"attribute": fc.AttrNationalI, "displayName": "Identifiant national"}, core.Read},
	} {
		if _, err := h.StoreCentral(u.ID, person(s.attr), core.Answer{From: s.from, Program: fc.Program}); err != nil {
			t.Fatal(err)
		}
	}
	e.offline()
	got := a.json("GET", "/api/tracker/trackedEntities?program="+fc.Program+"&orgUnits="+fc.Facility+
		"&filter="+fc.AttrNationalI+":eq:NAT-0001", nil, 200)
	if found := uids(got["trackedEntities"], "trackedEntity"); !slices.Contains(found, "SeedTe00001") {
		t.Errorf("a search by national ID finds %v", found)
	}
}

// Program owners in a client's save decide nothing: central's do. Otherwise a user who
// broke the glass could make another facility's enrollment stay on the hub. A save of a
// person registered elsewhere whom central gave to the facility is still kept.
func TestSavedProgramOwnersAreIgnored(t *testing.T) {
	const elsewhere = "OtherOu0001"
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	h := e.app.Hub
	u, err := h.Store.UserByName("nurse_a")
	if err != nil {
		t.Fatal(err)
	}
	store := func(p tracker.M, a core.Answer) {
		t.Helper()
		if _, err := h.StoreCentral(u.ID, tracker.M{"trackedEntities": []any{p}}, a); err != nil {
			t.Fatal(err)
		}
	}
	person := func(uid, owner string) tracker.M {
		return tracker.M{"trackedEntity": uid, "trackedEntityType": fc.TET, "orgUnit": elsewhere,
			"programOwners": []any{tracker.M{"program": fc.Program, "orgUnit": owner, "trackedEntity": uid}}}
	}
	saved := func(uid, enr, owner, name string) {
		p := person(uid, owner)
		p["attributes"] = []any{tracker.M{"attribute": fc.AttrFirstName, "value": name}}
		p["enrollments"] = []any{tracker.M{"enrollment": enr, "program": fc.Program, "orgUnit": fc.Facility, "status": "ACTIVE",
			"enrolledAt": "2026-10-07"}}
		store(p, core.Answer{From: core.Saved, Objects: map[string]bool{uid: true, enr: true}})
	}
	firstName := func(uid string) any {
		return uids(h.Index.Full(h.Index.Get(uid))["attributes"], "value")
	}

	store(person("OwnTe000001", elsewhere), core.Answer{From: core.Pulled, Program: fc.Program})
	saved("OwnTe000001", "OwnEn000001", fc.Facility, "Ada")
	if o := h.Index.Get("OwnEn000001"); o != nil {
		t.Errorf("an enrollment another facility owns is stored: %+v", o)
	}
	if got := tracker.ProgramOwner(h.Index.Get("OwnTe000001"), fc.Program); got != elsewhere {
		t.Errorf("the owner is %q, want %q", got, elsewhere)
	}

	store(person("OwnTe000002", fc.Facility), core.Answer{From: core.Pulled, Program: fc.Program})
	saved("OwnTe000002", "OwnEn000002", elsewhere, "Bea")
	if h.Index.Get("OwnEn000002") == nil {
		t.Error("an enrollment the facility owns is not stored")
	}
	if got, _ := firstName("OwnTe000002").([]string); !slices.Equal(got, []string{"Bea"}) {
		t.Errorf("the saved name: %v, want Bea", got)
	}

	// Nothing held: a client's word is not stored as central's.
	saved("OwnTe000003", "OwnEn000003", fc.Facility, "Cora")
	if o := h.Index.Get("OwnTe000003"); o != nil {
		t.Errorf("a person registered elsewhere is stored: %+v", o)
	}
}
