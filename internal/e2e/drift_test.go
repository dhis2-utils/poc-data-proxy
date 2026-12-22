package e2e

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/dhis2/facility-hub/internal/core"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// The hub's copy follows central's (review R-28): an online read with a narrow fields
// list keeps the stored person and program of an enrollment, and central's data values
// replace the hub's, from a pull or an online read that holds them, so a value cleared
// on central goes from the hub too.
func TestCopyFollowsCentral(t *testing.T) {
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
	if o := h.Index.Get("SeedEn00001"); o == nil || o.TE != "SeedTe00001" {
		t.Fatalf("seeded enrollment not pulled: %+v", o)
	}

	// GET /api/tracker/enrollments/<E>?fields=enrollment,orgUnit,status, with a change.
	narrow := tracker.M{"enrollments": []any{tracker.M{"enrollment": "SeedEn00001", "orgUnit": fc.Facility, "status": "COMPLETED"}}}
	if _, err := h.StoreCentral(u.ID, narrow, core.Answer{From: core.Read}); err != nil {
		t.Fatal(err)
	}
	if o := h.Index.Get("SeedEn00001"); o == nil || o.TE != "SeedTe00001" || o.Program != fc.Program {
		t.Errorf("after a narrow read: %+v, want person and program kept", o)
	}
	narrowEv := tracker.M{"events": []any{tracker.M{"event": "SeedEv00001", "status": "COMPLETED"}}}
	if _, err := h.StoreCentral(u.ID, narrowEv, core.Answer{From: core.Read}); err != nil {
		t.Fatal(err)
	}
	if o := h.Index.Get("SeedEv00001"); o == nil || o.TE != "SeedTe00001" || o.Enrollment != "SeedEn00001" ||
		o.Program != fc.Program || o.Stage != fc.Stage1 {
		t.Errorf("event after a narrow read: %+v, want parents kept", o)
	}

	ev := func(updated string, dvs ...any) tracker.M {
		return tracker.M{"events": []any{tracker.M{"event": "SeedEv00001", "enrollment": "SeedEn00001", "trackedEntity": "SeedTe00001",
			"program": fc.Program, "programStage": fc.Stage1, "orgUnit": fc.Facility, "status": "ACTIVE",
			"occurredAt": "2026-10-07T00:00:00.000", "createdAt": "2026-10-07T00:00:00.000", "updatedAt": updated, "dataValues": dvs}}}
	}
	values := func() []any {
		o := h.Index.Get("SeedEv00001")
		dv, _ := h.Index.Full(o)["dataValues"].([]any)
		return dv
	}
	if _, err := h.StoreCentral(u.ID, ev("2026-11-01T00:00:00.000", tracker.M{"dataElement": "DeWeight001", "value": "70"}), core.Answer{From: core.Pulled}); err != nil {
		t.Fatal(err)
	}
	if dv := values(); len(dv) != 1 {
		t.Fatalf("data values %v, want one", dv)
	}
	// An online read naming other fields keeps the values: central leaves out the keys
	// a fields list does not name (checked on 2.42.7.1 and 2.43.2.1, 2 December 2026).
	if _, err := h.StoreCentral(u.ID, tracker.M{"events": []any{tracker.M{"event": "SeedEv00001", "status": "ACTIVE"}}},
		core.Answer{From: core.Read}); err != nil {
		t.Fatal(err)
	}
	if dv := values(); len(dv) != 1 {
		t.Errorf("after an online read: data values %v, want kept", dv)
	}
	// The pull's whole event without the value: cleared on central.
	if _, err := h.StoreCentral(u.ID, ev("2026-11-02T00:00:00.000"), core.Answer{From: core.Pulled}); err != nil {
		t.Fatal(err)
	}
	if dv := values(); len(dv) != 0 {
		t.Errorf("after a pull: data values %v, want none", dv)
	}
	// So does an online read that holds the event's data values.
	if _, err := h.StoreCentral(u.ID, ev("2026-11-03T00:00:00.000", tracker.M{"dataElement": "DeWeight001", "value": "71"}), core.Answer{From: core.Pulled}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.StoreCentral(u.ID, tracker.M{"events": []any{tracker.M{"event": "SeedEv00001", "updatedAt": "2026-11-04T00:00:00.000",
		"dataValues": []any{}}}}, core.Answer{From: core.Read}); err != nil {
		t.Fatal(err)
	}
	if dv := values(); len(dv) != 0 {
		t.Errorf("after an online read with the event's data values: %v, want none", dv)
	}
}

// A completed enrollment saved online carries no update time until the next pull
// (the client's is stripped); retention must not take it for an old one and keep only
// a stub of it.
func TestNoTimeIsNotOld(t *testing.T) {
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
	if err := h.Store.SetState("retention", []byte(`{"defaultMonths":12}`)); err != nil {
		t.Fatal(err)
	}
	enr := tracker.M{"enrollments": []any{tracker.M{"enrollment": "NoTimeEn001", "trackedEntity": "SeedTe00001", "program": fc.Program,
		"orgUnit": fc.Facility, "status": "COMPLETED", "enrolledAt": "2026-10-07", "occurredAt": "2026-10-07"}}}
	if _, err := h.StoreCentral(u.ID, enr, core.Answer{From: core.Saved, Objects: map[string]bool{"NoTimeEn001": true}}); err != nil {
		t.Fatal(err)
	}
	if o := h.Index.Get("NoTimeEn001"); o == nil || o.Stub {
		t.Errorf("enrollment saved online: %+v, want stored whole", o)
	}
}

// Two offline imports of one new person at the same time: one creates it, the other
// is refused as a create of an existing object (review R-33). Validation and storage
// used to run under a shared lock only, so both could validate as creates.
func TestConcurrentCreatesOneWins(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a, b := e.android("nurse_a"), e.android("nurse_a")
	a.json("GET", "/api/me", nil, 200)
	e.sync()
	e.offline()
	const create = "/api/tracker?async=false&importStrategy=CREATE&atomicMode=ALL"
	for i := range 20 {
		te, enr := fmt.Sprintf("RaceTe%05d", i), fmt.Sprintf("RaceEn%05d", i)
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for j, c := range []*client{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[j], _ = c.do("POST", create, newPatient(te, enr, "Race", "", nil))
			}()
		}
		wg.Wait()
		if ok := (codes[0] == 200) != (codes[1] == 200); !ok {
			t.Fatalf("round %d: answers %v, want one 200", i, codes)
		}
	}
}

// A local save stored while a pull writes central's version of the same event wins:
// the pull read the event as synced, and wrote over the save, marked synced, so the
// edit could be finished as sent without having been sent (review R-33).
func TestPullDoesNotOverwriteSaveInBetween(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.android("nurse_a")
	a.json("GET", "/api/me", nil, 200)
	e.sync()
	h := e.app.Hub
	u, err := h.Store.UserByName("nurse_a")
	if err != nil {
		t.Fatal(err)
	}
	e.offline()
	for i := range 30 {
		if err := h.Store.SetSyncState(h.Store.DB(), "SeedEv00001", store.SyncSynced); err != nil {
			t.Fatal(err)
		}
		central := tracker.M{"events": []any{tracker.M{"event": "SeedEv00001", "enrollment": "SeedEn00001", "trackedEntity": "SeedTe00001",
			"program": fc.Program, "programStage": fc.Stage1, "orgUnit": fc.Facility, "status": "ACTIVE",
			"occurredAt": "2026-10-07T00:00:00.000", "createdAt": "2026-10-07T00:00:00.000",
			"updatedAt": fmt.Sprintf("2026-11-01T00:00:%02d.000", i), "dataValues": []any{}}}}
		var wg sync.WaitGroup
		var code int
		wg.Add(2)
		go func() {
			defer wg.Done()
			code, _ = a.do("POST", postSync, event("SeedEv00001", "SeedEn00001", fc.Stage1))
		}()
		go func() {
			defer wg.Done()
			if _, err := h.StoreCentral(u.ID, central, core.Answer{From: core.Pulled}); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if o := h.Index.Get("SeedEv00001"); code == 200 && (o == nil || o.SyncState != store.SyncPending) {
			t.Fatalf("round %d: saved offline, then the event is %+v, want pending", i, o)
		}
	}
}

// A person's attributes central's answer covers but leaves out are cleared on central,
// and go from the hub's copy too; those it does not cover stay. A pull for a program
// covers that program's attributes, an answer without a program the person type's, and
// an enrollment's answer those of its own program. A list the answer leaves out, and a
// client's save, clear nothing.
func TestCopyDropsClearedAttributesItCovers(t *testing.T) {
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
	person := func(updated string, attrs ...string) tracker.M {
		var list []any
		for i := 0; i < len(attrs); i += 2 {
			list = append(list, tracker.M{"attribute": attrs[i], "value": attrs[i+1]})
		}
		return tracker.M{"trackedEntities": []any{tracker.M{"trackedEntity": "SeedTe00001", "trackedEntityType": fc.TET,
			"orgUnit": fc.Facility, "createdAt": "2026-10-07T00:00:00.000", "updatedAt": updated, "attributes": list}}}
	}
	held := func() []string {
		attrs, _ := h.Index.Full(h.Index.Get("SeedTe00001"))["attributes"].([]any)
		return uids(attrs, "attribute")
	}
	// Central lists the program's attributes on each enrollment too.
	enrollment := func(updated string, attrs ...string) tracker.M {
		var list []any
		for i := 0; i < len(attrs); i += 2 {
			list = append(list, tracker.M{"attribute": attrs[i], "value": attrs[i+1]})
		}
		return tracker.M{"enrollments": []any{tracker.M{"enrollment": "SeedEn00001", "trackedEntity": "SeedTe00001", "program": fc.Program,
			"orgUnit": fc.Facility, "status": "ACTIVE", "enrolledAt": "2026-10-07T00:00:00.000", "createdAt": "2026-10-07T00:00:00.000",
			"updatedAt": updated, "attributes": list}}}
	}
	enrolled := func() []string {
		attrs, _ := h.Index.Full(h.Index.Get("SeedEn00001"))["attributes"].([]any)
		return uids(attrs, "attribute")
	}
	all := []string{fc.AttrFirstName, "Sia", fc.AttrLastName, "Kamara", fc.AttrNationalI, "NAT-0001"}
	store := func(p tracker.M, ans core.Answer) {
		t.Helper()
		if _, err := h.StoreCentral(u.ID, p, ans); err != nil {
			t.Fatal(err)
		}
	}
	store(person("2026-11-01T00:00:00.000", all...), core.Answer{From: core.Pulled, Program: fc.Program})
	if got := held(); len(got) != 3 {
		t.Fatalf("attributes %v, want three", got)
	}

	// A pull for the TB program without the national ID and the last name: the national
	// ID is the program's, so it goes; the last name is the person type's, so it stays.
	store(person("2026-11-02T00:00:00.000", fc.AttrFirstName, "Sia"), core.Answer{From: core.Pulled, Program: fc.Program})
	if got := held(); !slices.Equal(got, []string{fc.AttrFirstName, fc.AttrLastName}) {
		t.Errorf("after a pull for the program: %v, want first and last name", got)
	}
	// An online read without a program covers the person type's attributes too.
	store(person("2026-11-03T00:00:00.000", fc.AttrFirstName, "Sia"), core.Answer{From: core.Read})
	if got := held(); !slices.Equal(got, []string{fc.AttrFirstName}) {
		t.Errorf("after an online read without a program: %v, want first name", got)
	}
	// An enrollment's answer covers its program's attributes.
	store(enrollment("2026-11-01T00:00:00.000", fc.AttrFirstName, "Sia", fc.AttrNationalI, "NAT-0001"), core.Answer{From: core.Pulled, Program: fc.Program})
	store(enrollment("2026-11-02T00:00:00.000", fc.AttrFirstName, "Sia"), core.Answer{From: core.Pulled, Program: fc.Program})
	if got := enrolled(); !slices.Equal(got, []string{fc.AttrFirstName}) {
		t.Errorf("the enrollment after a pull without the national ID: %v, want first name", got)
	}
	// A narrow read without attributes keeps them, and a client's save adds to them.
	store(tracker.M{"trackedEntities": []any{tracker.M{"trackedEntity": "SeedTe00001", "orgUnit": fc.Facility}}}, core.Answer{From: core.Read})
	store(person("", fc.AttrLastName, "Conteh"), core.Answer{From: core.Saved, Objects: map[string]bool{"SeedTe00001": true}})
	if got := held(); !slices.Equal(got, []string{fc.AttrFirstName, fc.AttrLastName}) {
		t.Errorf("after a narrow read and a save: %v, want first and last name", got)
	}
}
