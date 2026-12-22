package e2e

// The order of saves of one record (review O-11 and what followed from it): attributes
// sent under an enrollment are the person's; a fix sends what its author entered, not what
// a colleague has replaced since; and what a user saves online takes the place of the same
// values in their own saves that still wait.

import (
	"fmt"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/store"
)

// lastName is a save of a person's last name alone, as Android sends an edit.
func lastName(te, v string) map[string]any {
	return map[string]any{"trackedEntity": te, "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": v}}}
}

// enrollmentWith is a save of an enrollment of OwnTe000001 alone, with the person's national
// ID under it ("" for none).
func enrollmentWith(enr, program, nat string) map[string]any {
	en := map[string]any{"enrollment": enr, "trackedEntity": "OwnTe000001", "program": program, "orgUnit": fc.Facility,
		"enrolledAt": "2026-10-07", "occurredAt": "2026-10-07", "status": "ACTIVE"}
	if nat != "" {
		en["attributes"] = []any{map[string]any{"attribute": fc.AttrNationalI, "value": nat}}
	}
	return map[string]any{"enrollments": []any{en}}
}

// passesThrough checks that n saves wait, none of which the push can send.
func passesThrough(e *env, n int) {
	e.t.Helper()
	if got := e.app.Hub.Store.CountOutbox(store.OutboxPending); got != n || !e.app.Hub.PassThrough() {
		e.t.Fatalf("%d saves wait, want %d; requests pass to central: %v\n%s", got, n, e.app.Hub.PassThrough(), outboxSummary(e))
	}
}

// afterLogin has nurse_a log in again and the outbox go, and checks an attribute of the
// person on central and that nothing waits or is refused.
func afterLogin(e *env, a *client, attr, want string) {
	e.t.Helper()
	a.login()
	e.sync()
	e.sync()
	if got := attrOf(e.central.Object("OwnTe000001"), attr); got != want {
		e.t.Errorf("central ends with %q, want %q\n%s", got, want, outboxSummary(e))
	}
	if n, r := e.app.Hub.Store.CountOutbox(store.OutboxPending), e.app.Hub.Store.CountIssues(); n != 0 || r != 0 {
		e.t.Errorf("%d saves wait and %d are refused, want none", n, r)
	}
}

// A person's attributes sent under an enrollment keep their place in the order: before a
// later save of the person, or of another enrollment that holds the same attribute. An
// enrollment without attributes holds nothing back.
func TestEnrollmentAttributesKeepTheirOrder(t *testing.T) {
	first, other := enrollmentWith("OwnEn000001", fc.Program, "NAT-41"), enrollmentWith("OwnEn000009", fc.ProgramHIV, "NAT-42")
	person := func(nat string) map[string]any { return tesOf(personWith("OwnTe000001", "Name", nat)) }
	for _, c := range []struct {
		name         string
		older, newer map[string]any
		waits        bool
	}{
		{"enrollment, then person", first, person("NAT-42"), true},
		{"person, then enrollment", person("NAT-41"), other, true},
		{"two enrollments", first, other, true},
		{"enrollment without attributes, then person", enrollmentWith("OwnEn000001", fc.Program, ""), person("NAT-42"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.central.Seed("OwnTe000001", "OwnEn000001", "Before", "NAT-1", nil)
			e.setup()
			a, b := e.web("nurse_a"), e.web("nurse_b")
			a.login()
			b.login()
			e.sync()
			e.offline()
			a.json("POST", postSync, c.older, 200)
			b.json("POST", postSync, c.newer, 200)
			e.central.RevokeTokensOf("nurse_a")
			e.online()
			e.sync()
			if c.waits {
				passesThrough(e, 2)
			} else {
				passesThrough(e, 1)
			}
			afterLogin(e, a, fc.AttrNationalI, "NAT-42")
		})
	}
}

// The author's fix of a later refusal leaves alone what a colleague saved over an earlier
// refused save of the same record: that refusal stays open for a hub manager.
func TestFixLeavesOvertakenRefusalAlone(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("OwnTe000001", "OwnEn000001", "Before", "NAT-1", nil)
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("OwnTe000001", "January", "NAT-9090")), 200)
	e.online()
	e.sync()
	b.json("POST", postSync, tesOf(personWith("OwnTe000001", "February", "")), 200)
	e.sync()
	e.offline()
	a.json("POST", postSync, tesOf(lastName("OwnTe000001", "March")), 200)
	e.central.Users["nurse_a"].OrgUnits = []string{fc.OtherFacility}
	e.online()
	e.app.Worker.Push(t.Context())
	e.central.Users["nurse_a"].OrgUnits = []string{fc.Facility}
	if n := e.app.Hub.Store.CountIssues(); n != 2 {
		t.Fatalf("%d refusals, want both of nurse_a's\n%s", n, outboxSummary(e))
	}
	e.central.SetAttribute("OtherTe0099", fc.AttrNationalI, "NAT-0")
	a.json("POST", postSync, tesOf(lastName("OwnTe000001", "April")), 200)
	e.sync()
	c := e.central.Object("OwnTe000001")
	if f, l, n := attrOf(c, fc.AttrFirstName), attrOf(c, fc.AttrLastName), attrOf(c, fc.AttrNationalI); f != "February" || l != "April" || n != "NAT-1" {
		t.Errorf("central has %q %q %q, want February April NAT-1", f, l, n)
	}
	open, err := e.app.Hub.Refusals.Open()
	if err != nil || len(open.All) != 1 || !open.All[0].Why.Codes()["E1064"] {
		t.Errorf("open refusals %+v %v, want the one that was not fixed (E1064)", open, err)
	}
}

// Two refused edits of one person, neither overtaken: a fix of one field sends both.
func TestFixSendsBothRefusedEdits(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("OwnTe000001", "OwnEn000001", "Before", "NAT-1", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	a.json("POST", postSync, tesOf(personWith("OwnTe000001", "Corrected", "")), 200)
	a.json("POST", postSync, tesOf(lastName("OwnTe000001", "Wrong")), 200)
	e.central.Users["nurse_a"].OrgUnits = []string{fc.OtherFacility}
	e.online()
	e.app.Worker.Push(t.Context())
	e.central.Users["nurse_a"].OrgUnits = []string{fc.Facility}
	if n := e.app.Hub.Store.CountIssues(); n != 2 {
		t.Fatalf("%d refusals, want 2", n)
	}
	a.json("POST", postSync, tesOf(lastName("OwnTe000001", "Right")), 200)
	o := e.app.Hub.Index.Get("OwnTe000001")
	if got := attrOf(e.app.Hub.Index.Full(o), fc.AttrNationalI); got != "NAT-1" {
		t.Errorf("until the next pull the hub's copy has national ID %q, want central's NAT-1", got)
	}
	e.sync()
	c := e.central.Object("OwnTe000001")
	if attrOf(c, fc.AttrFirstName) != "Corrected" || attrOf(c, fc.AttrLastName) != "Right" || e.app.Hub.Store.CountIssues() != 0 {
		t.Errorf("central has %q %q, %d refusals open; want Corrected Right, 0", attrOf(c, fc.AttrFirstName),
			attrOf(c, fc.AttrLastName), e.app.Hub.Store.CountIssues())
	}
}

// Capture web sends a new person's attributes under the enrollment too. When central
// refuses the registration as a duplicate and the nurse corrects the ID online, the
// enrollment that waited for the person goes after the fix, and must not put the refused
// ID back (review O-18).
func TestOnlineFixIsNotUndoneByWhatWaitedForIt(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	reg := newPatient("OwnTe000001", "OwnEn000001", "New", "NAT-9090", map[string]string{"OwnEv000001": fc.Stage1})
	te := reg["trackedEntities"].([]any)[0].(map[string]any)
	te["enrollments"].([]any)[0].(map[string]any)["attributes"] = te["attributes"]
	a.json("POST", postSync, reg, 200)
	e.online()
	e.sync()
	if n := e.app.Hub.Store.CountIssues(); n < 2 {
		t.Fatalf("%d refusals, want the person's and what it blocked\n%s", n, outboxSummary(e))
	}
	a.json("POST", postSync, tesOf(personWith("OwnTe000001", "New", "NAT-55")), 200)
	e.sync()
	e.sync()
	if got := attrOf(e.central.Object("OwnTe000001"), fc.AttrNationalI); got != "NAT-55" {
		t.Errorf("central ends with national ID %q, want the fix's NAT-55", got)
	}
	if e.central.Object("OwnEn000001") == nil || e.central.Object("OwnEv000001") == nil {
		t.Error("the enrollment or its event did not reach central")
	}
	if n := e.app.Hub.Store.CountIssues(); n != 0 {
		t.Errorf("%d refusals open\n%s", n, outboxSummary(e))
	}
}

// firstName is a save of OwnTe000001's first name alone.
func firstName(v string) map[string]any { return tesOf(personWith("OwnTe000001", v, "")) }

// Her save is refused, and a colleague's later one of the same field still waits for its
// author's login: her fix of another field does not put her value over the colleague's,
// also where hers was sent under the enrollment.
func TestFixLeavesColleaguesWaitingValueAlone(t *testing.T) {
	person := func(first, nat string) map[string]any { return tesOf(personWith("OwnTe000001", first, nat)) }
	enrollment := func(first, nat string) map[string]any {
		p := enrollmentWith("OwnEn000001", fc.Program, "")
		p["enrollments"].([]any)[0].(map[string]any)["attributes"] = personWith("OwnTe000001", first, nat)["attributes"]
		return p
	}
	onlyID := func(p map[string]any, coll string) map[string]any {
		o := p[coll].([]any)[0].(map[string]any)
		o["attributes"] = o["attributes"].([]any)[1:]
		return p
	}
	for _, c := range []struct {
		name         string
		refused, fix map[string]any
	}{
		{"person", person("ByB", "NAT-7"), onlyID(person("", "NAT-77"), "trackedEntities")},
		{"enrollment", enrollment("ByB", "NAT-7"), onlyID(enrollment("", "NAT-77"), "enrollments")},
	} {
		for _, offline := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, fixed offline %v", c.name, offline), func(t *testing.T) {
				e := newEnv(t)
				e.central.Seed("OwnTe000001", "OwnEn000001", "Before", "NAT-1", nil)
				e.setup()
				a, b := e.web("nurse_a"), e.web("nurse_b")
				a.login()
				b.login()
				e.sync()
				e.offline()
				b.json("POST", postSync, c.refused, 200)
				a.json("POST", postSync, firstName("ByA"), 200)
				e.central.RevokeTokensOf("nurse_a")
				u := e.central.Users["nurse_b"] // central refuses hers
				u.OrgUnits, u.ProgramWrite = []string{fc.OtherFacility}, false
				e.online()
				e.app.Worker.Push(t.Context())
				u.OrgUnits, u.ProgramWrite = []string{fc.Facility}, true
				passesThrough(e, 1)
				if n := e.app.Hub.Store.CountIssues(); n != 1 {
					t.Fatalf("%d refusals, want hers", n)
				}
				if offline {
					e.offline()
				}
				b.json("POST", postSync, c.fix, 200)
				if offline {
					e.online()
				}
				a.login()
				e.sync()
				e.sync()
				p := e.central.Object("OwnTe000001")
				if f, n := attrOf(p, fc.AttrFirstName), attrOf(p, fc.AttrNationalI); f != "ByA" || n != "NAT-77" {
					t.Errorf("central ends with %q %q, want the colleague's ByA and her NAT-77\n%s", f, n, outboxSummary(e))
				}
				if n := e.app.Hub.Store.CountIssues(); n != 1 {
					t.Errorf("%d refusals open, want hers: its first name was not sent again", n)
				}
			})
		}
	}
}
