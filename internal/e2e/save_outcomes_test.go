package e2e

// What becomes of saves that central refuses, does not answer or gets out of turn
// (reviews R-47, O-05, O-06, O-08, O-11, O-12, O-13, O-15): a save confirmed to a nurse
// reaches central once, or is refused where a hub manager sees it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/aggregate"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/store"
)

func personWith(te, first, nat string) map[string]any {
	attrs := []any{map[string]any{"attribute": fc.AttrFirstName, "value": first}}
	if nat != "" {
		attrs = append(attrs, map[string]any{"attribute": fc.AttrNationalI, "value": nat})
	}
	return map[string]any{"trackedEntity": te, "trackedEntityType": fc.TET, "orgUnit": fc.Facility, "attributes": attrs}
}

func tesOf(ps ...any) map[string]any { return map[string]any{"trackedEntities": ps} }

func outboxSummary(e *env) string {
	rows, err := e.app.Hub.Store.DB().Query(`SELECT seq, user_id, state, attempts, coalesce(depends_on_seq,0), kind FROM outbox ORDER BY seq`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var seq, u, dep int64
		var st, kind string
		var att int
		rows.Scan(&seq, &u, &st, &att, &dep, &kind)
		out = append(out, fmt.Sprintf("#%d %s user=%d %s attempts=%d dep=%d", seq, kind, u, st, att, dep))
	}
	return strings.Join(out, "; ")
}

func attrOf(o map[string]any, attr string) string {
	b, _ := json.Marshal(o["attributes"])
	var as []struct{ Attribute, Value string }
	json.Unmarshal(b, &as)
	for _, a := range as {
		if a.Attribute == attr {
			return a.Value
		}
	}
	return ""
}

func byUser(o map[string]any, k string) string {
	m, _ := o[k].(map[string]any)
	return fmt.Sprint(m["username"])
}

// A manager discards the refusal of a first edit while a second edit of the same person
// waits, tried once (a passing 503) or not: the second still reaches central.
func TestDiscardKeepsLaterWaitingSave(t *testing.T) {
	for _, tried := range []bool{false, true} {
		t.Run(fmt.Sprintf("second edit tried before=%v", tried), func(t *testing.T) {
			e := newEnv(t)
			e.central.Seed("DscTe000001", "DscEn000001", "Before", "NAT-3131", nil)
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.sync()
			e.offline()
			e.central.Seed("OtherTe0074", "OtherEn0074", "Other", "NAT-7474", nil)
			a.json("POST", postSync, tesOf(personWith("DscTe000001", "First", "NAT-7474")), 200)
			a.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "DscTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
				"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "SecondEdit"}}}), 200)
			e.online()
			e.central.FailImportsOf = map[string]int{"SecondEdit": 503}
			e.sync()
			e.central.FailImportsOf = nil
			if !tried {
				h.Store.DB().Exec(`UPDATE outbox SET attempts = 0 WHERE state = 'pending'`)
			}
			discardInstruction(e, "d-1", groupWith(e, "E1064"), "")
			e.sync()
			e.sync()
			if attrOf(e.central.Object("DscTe000001"), fc.AttrLastName) != "SecondEdit" {
				t.Errorf("the second edit, never refused, did not reach central\n%s", outboxSummary(e))
			}
			if n := h.Store.CountIssues(); n != 0 {
				t.Errorf("%d issues open after the discard", n)
			}
			if o := h.Index.Get("DscTe000001"); o.SyncState != store.SyncSynced {
				t.Errorf("the hub's copy is %s, want synced", o.SyncState)
			}
		})
	}
}

// A save tried before (its author's token was refused) is still sent when the hub's copy
// of its record has become synced another way since.
func TestWaitingSaveIsSentAfterRecordSyncedAnotherWay(t *testing.T) {
	for _, fix := range []string{"author fixes online", "manager discards"} {
		t.Run(fix, func(t *testing.T) {
			e := newEnv(t)
			e.central.Seed("SkpTe000001", "SkpEn000001", "Before", "NAT-3131", nil)
			e.setup()
			a, b := e.web("nurse_a"), e.web("nurse_b")
			a.login()
			b.login()
			e.sync()
			e.offline()
			e.central.Seed("OtherTe0073", "OtherEn0073", "Other", "NAT-7373", nil)
			a.json("POST", postSync, tesOf(personWith("SkpTe000001", "ByA", "NAT-7373")), 200) // refused: duplicate
			b.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "SkpTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
				"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "LastNameByB"}}}), 200)
			e.central.RevokeTokensOf("nurse_b")
			e.online()
			e.sync()
			if fix == "manager discards" {
				discardInstruction(e, "d-1", groupWith(e, "E1064"), "")
				e.sync()
			} else {
				a.json("POST", postSync, tesOf(personWith("SkpTe000001", "ByA", "NAT-3132")), 200)
			}
			b.login()
			e.sync()
			if attrOf(e.central.Object("SkpTe000001"), fc.AttrLastName) != "LastNameByB" {
				t.Errorf("nurse_b's confirmed save never reached central\n%s", outboxSummary(e))
			}
		})
	}
}

// A Resend of a later refusal of a record does not send again the refused save its
// author has corrected since.
func TestResendLeavesFixedRefusalAlone(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("OldTe000001", "OldEn000001", "Before", "NAT-8001", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	// January: a correction refused as a duplicate, then fixed by the author.
	e.offline()
	e.central.Seed("OtherTe0080", "OtherEn0080", "Other", "NAT-8080", nil)
	a.json("POST", postSync, tesOf(personWith("OldTe000001", "January", "NAT-8080")), 200)
	e.online()
	e.sync()
	e.offline()
	a.json("POST", postSync, tesOf(personWith("OldTe000001", "February", "NAT-8002")), 200)
	e.online()
	e.sync()
	e.sync()
	// The other person's number is corrected on central: nothing blocks NAT-8080 now.
	e.central.SetAttribute("OtherTe0080", fc.AttrNationalI, "NAT-0000")
	// March: another edit (the last name only) is refused, for a reason fixed on central.
	e.offline()
	a.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "OldTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "March"}}}), 200)
	e.central.Users["nurse_a"].OrgUnits = []string{fc.OtherFacility}
	e.online()
	if err := e.app.Worker.Push(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.central.Users["nurse_a"].OrgUnits = []string{fc.Facility}
	e.sync()
	g := groupWith(e, "E1000")
	if g == nil {
		t.Fatal("not refused with E1000")
	}
	retry(e, "r-march", g)
	e.sync()
	c := e.central.Object("OldTe000001")
	if attrOf(c, fc.AttrFirstName) != "February" || attrOf(c, fc.AttrNationalI) != "NAT-8002" {
		t.Errorf("January's refused values, corrected in February, are back on central")
	}
	if attrOf(c, fc.AttrLastName) != "March" {
		t.Errorf("the resent edit is not on central: last name %q", attrOf(c, fc.AttrLastName))
	}
}

// A Resend of one refused object of a save sends that object only, and leaves another
// refusal of the save's other objects open.
func TestResendOfOneObjectKeepsOtherRefusal(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	// #1: a registration whose event central refuses (E1095), person and enrollment taken.
	a.json("POST", postSync, newPatient("TwoTe000001", "TwoEn000001", "First", "NAT-1111", map[string]string{"TwoEv000001": fc.Stage2}), 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	// #2: later, a correction of the person, refused as a duplicate (E1064).
	e.offline()
	e.central.Seed("OtherTe0070", "OtherEn0070", "Other", "NAT-7070", nil)
	a.json("POST", postSync, tesOf(personWith("TwoTe000001", "Corrected", "NAT-7070")), 200)
	e.online()
	e.sync()
	dup := groupWith(e, "E1064")
	if dup == nil {
		t.Fatal("the correction was not refused")
	}
	// Stage access is put right; the manager resends the E1095 group only.
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	g := groupWith(e, "E1095")
	if g == nil {
		t.Fatalf("no E1095 group: %v", refusedGroups(e))
	}
	retry(e, "r-stage", g)
	e.sync()
	e.sync()
	if groupWith(e, "E1064") == nil {
		t.Errorf("the refused correction's issue closed although central never took it")
	}
	if groupWith(e, "E1095") != nil || e.central.Object("TwoEv000001") == nil {
		t.Errorf("the resent event is not on central: %v", refusedGroups(e))
	}
}

// The same with a superseded refusal: a Resend of another object of the save leaves
// central's newer version alone.
func TestResendOfOneObjectKeepsSupersededOne(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("SupTe000001", "SupEn000001", "Before", "NAT-1212", nil)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.central.Seed("OtherTe0071", "OtherEn0071", "Other", "NAT-7171", nil)
	e.setup()
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0072", "OtherEn0072", "Other", "NAT-7272", nil)
	// One Android upload: the person's correction and a new event of the same person.
	p := map[string]any{"trackedEntities": []any{personWith("SupTe000001", "HubEdit", "NAT-7272")},
		"events": event("SupEv000001", "SupEn000001", fc.Stage2)["events"]}
	a.json("POST", postSync, p, 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	time.Sleep(2100 * time.Millisecond)
	e.central.SetAttribute("SupTe000001", fc.AttrFirstName, "NewerOnCentral")
	e.sync()
	e.sync()
	e.central.SetAttribute("OtherTe0072", fc.AttrNationalI, "NAT-0000")
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	for _, g := range refusedGroups(e) {
		if g["code"] == "E1095" {
			retry(e, "r-ev", g)
		}
	}
	e.sync()
	c := e.central.Object("SupTe000001")
	if attrOf(c, fc.AttrFirstName) != "NewerOnCentral" {
		t.Errorf("a resend of the event sent the superseded person over central's newer version")
	}
	if e.central.Object("SupEv000001") == nil {
		t.Error("the resent event is not on central")
	}
	if groupWith(e, "E1064") == nil {
		t.Error("the superseded refusal closed without a decision")
	}
}

// A record whose refused registration its author fixed is on central: the discard of a
// later refusal of it does not make it a tombstone on the hub (R-47).
func TestDiscardAfterFixIsNoTombstone(t *testing.T) {
	for _, how := range []string{"offline", "online"} {
		t.Run("fixed "+how, func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.sync()
			e.offline()
			e.central.Seed("OtherTe0090", "OtherEn0090", "Other", "NAT-9090", nil)
			a.json("POST", postSync, newPatient("LivTe000001", "LivEn000001", "Live", "NAT-9090", nil), 200)
			e.online()
			e.sync()
			if how == "offline" {
				e.offline()
			}
			a.json("POST", postSync, newPatient("LivTe000001", "LivEn000001", "Live", "NAT-9091", nil), 200)
			if how == "offline" {
				e.online()
			}
			e.sync()
			e.sync()
			// Later: an offline correction refused as a duplicate; central does not show
			// the author the person any more (moved, or access taken).
			e.offline()
			e.central.Seed("OtherTe0091", "OtherEn0091", "Other", "NAT-9292", nil)
			a.json("POST", postSync, tesOf(personWith("LivTe000001", "Live", "NAT-9292")), 200)
			e.online()
			e.sync()
			dup := groupWith(e, "E1064")
			if dup == nil {
				t.Fatalf("not refused: %v", refusedGroups(e))
			}
			e.central.Hide("LivTe000001")
			discardInstruction(e, "d-1", dup, "")
			e.sync()
			o := h.Index.Get("LivTe000001")
			if o.Deleted {
				t.Errorf("a record central has is a tombstone on the hub")
			}
		})
	}
}

// A manager discards one of two refusals of a record central never had: the registration
// stays refused, whole, with its enrollment and the hub's copy, and can be resent.
func TestDiscardOfLaterRefusalKeepsRegistration(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, newPatient("RegTe000001", "RegEn000001", "Reg", "NAT-9090", nil), 200)
	b.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "RegTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "ByB"}}}), 200)
	e.central.Users["nurse_b"].OrgUnits = []string{fc.OtherFacility}
	e.online()
	if err := e.app.Worker.Push(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.central.Users["nurse_b"].OrgUnits = []string{fc.Facility}
	e.sync()
	discardInstruction(e, "d-1", groupWith(e, "E1000"), "")
	e.sync()
	if g := groupWith(e, "E1000"); g != nil {
		t.Errorf("the discarded refusal is still open: %v", g)
	}
	if o := h.Index.Get("RegTe000001"); o.Deleted || o.SyncState != store.SyncRejected {
		t.Errorf("the registration, still refused, is deleted=%v %s on the hub", o.Deleted, o.SyncState)
	}
	e.central.SetAttribute("OtherTe0099", fc.AttrNationalI, "NAT-0000")
	g := groupWith(e, "E1064")
	if g == nil {
		t.Fatalf("the registration's refusal closed: %v", refusedGroups(e))
	}
	retry(e, "r-1", g)
	e.sync()
	e.sync()
	if e.central.Object("RegTe000001") == nil || e.central.Object("RegEn000001") == nil {
		t.Errorf("after the resend: person on central %v, enrollment %v", e.central.Object("RegTe000001") != nil, e.central.Object("RegEn000001") != nil)
	}
	// With the last refusal of such a record goes the record.
	e.offline()
	e.central.Seed("OtherTe0098", "OtherEn0098", "Other", "NAT-9898", nil)
	a.json("POST", postSync, newPatient("RegTe000002", "RegEn000002", "Reg", "NAT-9898", nil), 200)
	e.online()
	e.sync()
	discardInstruction(e, "d-2", groupWith(e, "E1064"), "")
	e.sync()
	if o := h.Index.Get("RegEn000002"); !o.Deleted || h.Store.CountIssues() != 0 {
		t.Errorf("a registration discarded whole is still on the hub, %d issues", h.Store.CountIssues())
	}
}

// The author's online fix of a refused person is answered while a Resend of another
// object of the same save is on its way: the enrollment the fix releases is sent too.
func TestFixAnsweredDuringPushSendsWhatWaited(t *testing.T) {
	e := newEnv(t)
	var arm atomic.Bool
	fixIn, pushIn, fixDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arm.Load() && r.Method == "POST" && r.URL.Path == "/api/tracker" {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			if bytes.Contains(b, []byte("RacEv000002")) { // the hub's push
				close(pushIn)
				<-fixDone
			} else if bytes.Contains(b, []byte("NAT-9999")) { // the nurse's online fix
				close(fixIn)
				<-pushIn
			}
		}
		e.central.ServeHTTP(w, r)
	})
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, twoRegistrations(), 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	g := groupWith(e, "E1095")
	if g == nil {
		t.Fatal(refusedGroups(e))
	}
	retry(e, "r-1", g)
	arm.Store(true)
	go func() {
		defer close(fixDone)
		a.json("POST", postSync, tesOf(personWith("RacTe000001", "One", "NAT-9999")), 200)
	}()
	<-fixIn
	e.sync()
	arm.Store(false)
	e.sync()
	if e.central.Object("RacTe000001") == nil || e.central.Object("RacEv000002") == nil {
		t.Fatal("the fix or the resent event is not on central")
	}
	if e.central.Object("RacEn000001") == nil {
		t.Errorf("the enrollment is not on central; %d issues\n%s", e.app.Hub.Store.CountIssues(), outboxSummary(e))
	}
}

// twoRegistrations is one upload: a person whose national ID (NAT-9090) a test gives to
// someone else, and one with an event of stage 2.
func twoRegistrations() map[string]any {
	p1 := newPatient("RacTe000001", "RacEn000001", "One", "NAT-9090", nil)
	p2 := newPatient("RacTe000002", "RacEn000002", "Two", "NAT-9002", map[string]string{"RacEv000002": fc.Stage2})
	return tesOf(append(p1["trackedEntities"].([]any), p2["trackedEntities"].([]any)...)...)
}

// The author's online fix of a person sends again what waited for the person, not an
// older refusal of the same event that a colleague's value has superseded since.
func TestFixLeavesSupersededRefusalAlone(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("RelTe000001", "RelEn000001", "Rel", "NAT-1", map[string]string{"RelEv000001": fc.Stage2})
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	ev := func(field string, v any) map[string]any {
		m := event("RelEv000001", "RelEn000001", fc.Stage2)
		if field != "" {
			m["events"].([]any)[0].(map[string]any)[field] = v
		}
		return m
	}
	weight := func(v string) []any { return []any{map[string]any{"dataElement": "DeWeight001", "value": v}} }
	// January: refused, no stage access.
	e.offline()
	jan := ev("dataValues", weight("11"))
	jan["events"].([]any)[0].(map[string]any)["scheduledAt"] = "2026-10-09"
	a.json("POST", postSync, jan, 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	// February: a colleague enters another value online.
	b.json("POST", postSync, ev("dataValues", weight("22")), 200)
	e.sync()
	// March: a correction of the person is refused; edits of the enrollment and the event
	// wait for it.
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("RelTe000001", "Rel", "NAT-9090")), 200)
	mar := ev("", nil)
	mar["enrollments"] = []any{map[string]any{"enrollment": "RelEn000001", "trackedEntity": "RelTe000001", "program": fc.Program, "orgUnit": fc.Facility,
		"enrolledAt": "2026-10-07", "occurredAt": "2026-10-07", "status": "ACTIVE"}}
	a.json("POST", postSync, mar, 200)
	e.online()
	e.sync()
	a.json("POST", postSync, tesOf(personWith("RelTe000001", "Rel", "NAT-2")), 200)
	e.sync()
	e.sync()
	st := e.app.Hub.Store
	if st.OutboxState(1) != store.OutboxRejected || st.OutboxState(3) != store.OutboxSynced || st.CountIssues() != 1 {
		t.Errorf("want January's save still refused, for a manager to decide on, and March's sent; %d issues\n%s", st.CountIssues(), outboxSummary(e))
	}
}

// Two edits of one record in one outage, each with its own fields (as Android sends
// them), the first refused and the second accepted: the refusal stays open, superseded,
// since central never got what the first one corrected.
func TestLaterSaveOfOtherFieldsKeepsRefusal(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("TwiTe000001", "TwiEn000001", "Before", "NAT-8101", nil)
	e.setup()
	h := e.app.Hub
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0081", "OtherEn0081", "Other", "NAT-8181", nil)
	a.json("POST", postSync, tesOf(personWith("TwiTe000001", "CorrectedByA", "NAT-8181")), 200)
	b.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "TwiTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "ByB"}}}), 200)
	e.online()
	e.sync()
	e.sync()
	if h.Store.CountIssues() != 1 || len(issueKeys(e)) != 1 {
		t.Errorf("nurse_a's confirmed correction was refused and is not reported: %d issues, on central %v", h.Store.CountIssues(), issueKeys(e))
	}
	if o := h.Index.Get("TwiTe000001"); o.SyncState != store.SyncSuperseded {
		t.Errorf("the hub's copy is %s, want superseded", o.SyncState)
	}
	if got := attrOf(e.central.Object("TwiTe000001"), fc.AttrLastName); got != "ByB" {
		t.Errorf("central has last name %q, want ByB", got)
	}
}

// The same when the colleague saves the other field online.
func TestOnlineSaveOfOtherFieldsKeepsRefusal(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("ColTe000001", "ColEn000001", "Before", "NAT-8201", nil)
	e.setup()
	h := e.app.Hub
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0082", "OtherEn0082", "Other", "NAT-8282", nil)
	a.json("POST", postSync, tesOf(personWith("ColTe000001", "CorrectedByA", "NAT-8282")), 200)
	e.online()
	e.sync()
	b.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "ColTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "ByB"}}}), 200)
	e.sync()
	if h.Store.CountIssues() != 1 {
		t.Errorf("nurse_a's refused correction is reported nowhere after nurse_b saved another field")
	}
	// The hub shows central's version again, whole.
	o := h.Index.Get("ColTe000001")
	if attrOf(o.Data, fc.AttrFirstName) != "Before" || attrOf(o.Data, fc.AttrLastName) != "ByB" {
		t.Errorf("the hub shows %q %q, want central's Before ByB", attrOf(o.Data, fc.AttrFirstName), attrOf(o.Data, fc.AttrLastName))
	}
	// A save that covers the refused fields closes it.
	b.json("POST", postSync, tesOf(personWith("ColTe000001", "Decided", "NAT-8202")), 200)
	if open, err := h.Refusals.Open(); err != nil || len(open.All) != 0 {
		t.Errorf("refusals open after a save of the refused fields: %+v %v", open, err)
	}
}

// "Resend as another user" on the changes of a user who cannot log in: a colleague's
// event that waited for them still goes to central as its own author's (review O-12).
func TestResendAsLeavesOthersSavesTheirs(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	a.json("POST", postSync, newPatient("ReaTe000001", "ReaEn000001", "Rea", "", nil), 200)
	b.json("POST", postSync, event("ReaEv000001", "ReaEn000001", fc.Stage1), 200)
	e.central.SetDisabled("nurse_a", true)
	e.online()
	e.sync()
	needsLoginFor(e, "nurse_a", 8*24*time.Hour)
	e.sync()
	retryAs(e, "r-as-admin", noLoginGroup(e), "hub_admin")
	e.sync()
	ev := e.central.Object("ReaEv000001")
	if ev == nil {
		t.Fatal("event not on central")
	}
	if byUser(ev, "createdBy") != "nurse_b" {
		t.Errorf("nurse_b's own event, whose login works, is on central as created by %s", byUser(ev, "createdBy"))
	}
}

// A change refused again for another reason after a Resend shows, here and on central,
// the reason central gave last (review O-13).
func TestRefusedAgainTakesNewReason(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("AgnTe000001", "AgnEn000001", "Again", "NAT-4141", map[string]string{"AgnEv000001": fc.Stage2})
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	a.json("POST", postSync, event("AgnEv000001", "AgnEn000001", fc.Stage2), 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	e.central.SoftDelete("AgnEv000001") // meanwhile deleted on central: E1082
	retry(e, "r-1", groupWith(e, "E1095"))
	e.sync()
	e.sync()
	// The hub closes a refusal of a record central has deleted, which it knows by its code.
	if g := refusedGroups(e); len(g) > 0 || h.Store.CountIssues() != 0 {
		t.Errorf("central said E1082 (deleted) and the hub still reports %v", g)
	}
}

// A save of two records waits for every earlier save of either, not only for the latest
// (review O-11).
func TestSaveWaitsForEveryEarlierSaveOfItsRecords(t *testing.T) {
	for _, second := range []bool{false, true} {
		t.Run(fmt.Sprintf("other entry between=%v", second), func(t *testing.T) {
			e := newEnv(t)
			e.central.Seed("OvrTe000001", "OvrEn000001", "Before", "NAT-1", nil)
			e.central.Seed("OvrTe000002", "OvrEn000002", "Second", "NAT-2", nil)
			e.setup()
			a, b := e.web("nurse_a"), e.web("nurse_b")
			a.login()
			b.login()
			e.sync()
			e.offline()
			a.json("POST", postSync, tesOf(personWith("OvrTe000001", "OlderByA", "")), 200)
			if second {
				b.json("POST", postSync, tesOf(personWith("OvrTe000002", "Interim", "")), 200)
			}
			b.json("POST", postSync, tesOf(personWith("OvrTe000001", "NewerByB", ""), personWith("OvrTe000002", "SecondNew", "")), 200)
			e.central.RevokeTokensOf("nurse_a")
			e.online()
			e.sync()
			a.login() // nurse_a logs in online again
			e.sync()
			if got := attrOf(e.central.Object("OvrTe000001"), fc.AttrFirstName); got != "NewerByB" {
				t.Errorf("central ends with %q, want the later save NewerByB", got)
			}
		})
	}
}

// A save central never answers does not hold up the other saves, the pulls or the
// heartbeat, and is refused after a day of that (review O-08).
func TestUnansweredSaveDoesNotHoldUpSync(t *testing.T) {
	for _, mode := range []string{"504", "no answer"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			var drop atomic.Bool
			e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if drop.Load() && r.Method == "POST" && r.URL.Path == "/api/tracker" && r.ContentLength > 2000 {
					panic(http.ErrAbortHandler) // the hub's own time-out or a proxy's cut: no answer
				}
				e.central.ServeHTTP(w, r)
			})
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.offline()
			big := newPatient("BigTe000001", "BigEn000001", "Big "+strings.Repeat("x", 2500), "", nil)
			a.json("POST", postSync, big, 200)
			a.json("POST", postSync, newPatient("AftTe000001", "AftEn000001", "After", "", nil), 200)
			if mode == "504" {
				e.central.FailImportsOf = map[string]int{"BigTe000001": 504}
			} else {
				drop.Store(true)
			}
			e.online()
			hb := func() any { return e.central.DataStoreValue("facility-hub-status", h.HubID())["time"] }
			e.central.Seed("NewTe000001", "NewEn000001", "OnCentral", "", nil)
			cycle := func() {
				t.Helper()
				h.Monitor.Probe(context.Background(), e.cSrv.URL)
				if err := e.app.Worker.Cycle(context.Background()); err != nil {
					t.Errorf("the cycle failed: %v", err)
				}
			}
			cycle()
			if e.central.Object("AftTe000001") == nil {
				t.Error("the save after it did not reach central")
			}
			if h.Index.Get("NewTe000001") == nil {
				t.Error("nothing was pulled")
			}
			if hb() == nil {
				t.Error("no heartbeat was sent")
			}
			for range 11 {
				cycle()
			}
			if n := h.Store.CountIssues(); n != 0 {
				t.Fatalf("refused within the day: %d issues", n)
			}
			unansweredFor(e, 24*time.Hour)
			cycle()
			if g := groupWith(e, "NO_ANSWER"); g == nil || h.Store.CountOutbox(store.OutboxPending) != 0 {
				t.Errorf("not refused after a day: %v\n%s", refusedGroups(e), outboxSummary(e))
			}
		})
	}
}

// A payload the disk damaged does not keep the other saves from central, or the pulls
// from running; it is refused, and the hub says its store is damaged (review O-15).
func TestDamagedSaveDoesNotStopSync(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.offline()
	a.json("POST", postSync, newPatient("DmgTe000001", "DmgEn000001", "First", "", nil), 200)
	b.json("POST", postSync, newPatient("DmgTe000002", "DmgEn000002", "Second", "", nil), 200)
	h := e.app.Hub
	// A garbled 16-byte block of the first payload, as XTS leaves after a bad sector.
	if _, err := h.Store.DB().Exec(`UPDATE outbox SET payload_enc = substr(payload_enc,1,40) || randomblob(16) || substr(payload_enc,57) WHERE seq = (SELECT min(seq) FROM outbox)`); err != nil {
		t.Fatal(err)
	}
	// And an aggregate edit whose payload is all garbled.
	if _, err := h.Store.DB().Exec(`INSERT INTO outbox(seq, user_id, payload_enc, created_at, state, kind) VALUES(99,1,randomblob(80),?,'pending','aggregate')`, store.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Store.DB().Exec(`INSERT INTO outbox_objects(seq, uid, kind) VALUES(99,'form|cell','aggregate-cell')`); err != nil {
		t.Fatal(err)
	}
	e.online()
	for range 2 {
		if err := e.app.Worker.Cycle(context.Background()); err != nil {
			t.Errorf("the cycle failed: %v", err)
		}
	}
	if o := h.Index.Get("SeedTe00001"); o == nil {
		t.Error("nothing pulled either: a cycle stops at the push")
	}
	if e.central.Object("DmgTe000002") == nil {
		t.Error("nurse_b's undamaged save never reaches central")
	}
	if groupWith(e, "DAMAGED") == nil {
		t.Errorf("the damaged save is not reported: %v", refusedGroups(e))
	}
	if open, err := h.Refusals.Open(); err != nil || len(open.All) != 3 { // the person, the enrollment and the cell
		t.Errorf("open refusals: %+v %v, want 3", open, err)
	}
	if h.StoreDamaged() == "" {
		t.Error("the hub does not say its store is damaged")
	}
}

// A save that opens but holds no JSON is reported like a damaged one, whatever its kind,
// and does not keep the others from central.
func TestUnreadableSaveIsReported(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	a.json("POST", postSync, newPatient("BadTe000001", "BadEn000001", "First", "", nil), 200)
	mustPutValue(t, a, fc.AggDeNum, "7")
	a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
	entries, err := h.Store.PendingOutbox()
	if err != nil || len(entries) != 3 {
		t.Fatalf("%d entries wait (%v), want 3", len(entries), err)
	}
	for _, en := range entries {
		ct, err := h.Store.Seal(fmt.Sprintf("outbox:%d", en.Seq), en.Payload[:len(en.Payload)-1])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Store.DB().Exec(`UPDATE outbox SET payload_enc = ? WHERE seq = ?`, ct, en.Seq); err != nil {
			t.Fatal(err)
		}
	}
	a.json("POST", postSync, newPatient("GodTe000001", "GodEn000001", "Second", "", nil), 200)
	e.online()
	e.sync()
	if e.central.Object("GodTe000001") == nil {
		t.Error("the readable save did not reach central")
	}
	open, err := h.Refusals.Open()
	if err != nil || len(open.All) != 4 { // the person, the enrollment, the value and the note
		t.Fatalf("open refusals: %+v %v, want 4", open, err)
	}
	for _, is := range open.All {
		if !is.Why.Codes()["DAMAGED"] {
			t.Errorf("%s %s refused as %+v, want DAMAGED", is.Kind, is.Object, is.Why)
		}
	}
	if n := h.Store.CountOutbox(store.OutboxPending); n != 0 {
		t.Errorf("%d entries still wait", n)
	}
	if why := h.StoreDamaged(); why != "" {
		t.Errorf("the hub calls its store damaged, though the entries open: %s", why)
	}
}

// unansweredFor has the saves central gives no answer wait for d already.
func unansweredFor(e *env, d time.Duration) {
	e.t.Helper()
	if _, err := e.app.Hub.Store.DB().Exec(`UPDATE outbox SET unanswered_secs = ? WHERE unanswered_at <> ''`, int(d.Seconds())); err != nil {
		e.t.Fatal(err)
	}
}

// daysPass moves the last attempt of the saves central gave no answer three days back.
func daysPass(e *env) {
	e.t.Helper()
	ago := time.Now().Add(-72 * time.Hour).UTC()
	if _, err := e.app.Hub.Store.DB().Exec(`UPDATE outbox SET unanswered_at = ? WHERE unanswered_at <> ''`, ago.Format(time.RFC3339Nano)); err != nil {
		e.t.Fatal(err)
	}
}

func probeAndCycle(e *env) {
	e.app.Hub.Monitor.Probe(context.Background(), e.cSrv.URL)
	e.app.Worker.Cycle(context.Background())
}

// However long an outage is, it refuses nothing, whether one save waits or several:
// neither when central answers nothing at all, nor when only its ping does, as a web
// server in front of a dead database (review O-08).
func TestOutageRefusesNothing(t *testing.T) {
	for _, c := range []struct {
		ping          bool
		status, saves int
	}{{false, 503, 1}, {false, 503, 5}, {true, 503, 1}, {true, 503, 5}, {true, 500, 1}, {true, 500, 5}} {
		ping, saves := c.ping, c.saves
		t.Run(fmt.Sprintf("ping answered=%v, else %d, %d saves", ping, c.status, saves), func(t *testing.T) {
			e := newEnv(t)
			var down atomic.Bool
			e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if down.Load() && !(ping && r.URL.Path == "/api/system/ping") {
					w.WriteHeader(c.status)
					return
				}
				e.central.ServeHTTP(w, r)
			})
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.offline()
			for i := range saves {
				a.json("POST", postSync, newPatient(fmt.Sprintf("OutTe00000%d", i), fmt.Sprintf("OutEn00000%d", i), "Out", "", nil), 200)
			}
			e.online()
			down.Store(true)
			for range 30 { // an hour at most counts for each, if any does
				probeAndCycle(e)
				e.app.Worker.Push(context.Background()) // as the cycle's, before the probes find the outage
				daysPass(e)
			}
			if n := h.Store.CountIssues(); n != 0 || h.Store.CountOutbox(store.OutboxPending) != saves {
				t.Fatalf("%d issues, %d saves pending; want 0 and %d", n, h.Store.CountOutbox(store.OutboxPending), saves)
			}
			down.Store(false)
			e.online()
			e.sync()
			if n := h.Store.CountOutbox(store.OutboxSynced); n != saves {
				t.Errorf("%d saves reached central after the outage, want %d\n%s", n, saves, outboxSummary(e))
			}
		})
	}
}

// The time of an outage is no part of the day after which a save is refused: neither
// for a save that gets no answer before and after it, nor for one central fails on.
func TestOutageIsNoPartOfTheDay(t *testing.T) {
	for _, c := range [][2]int{{504, 504}, {504, 500}, {500, 500}} {
		before, after := c[0], c[1]
		t.Run(fmt.Sprint(before, " then ", after), func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			a := e.web("nurse_a")
			a.login()
			e.offline()
			a.json("POST", postSync, newPatient("StaTe000001", "StaEn000001", "Out", "", nil), 200)
			e.central.FailImportsOf = map[string]int{"StaTe000001": before}
			e.online()
			for range 12 {
				probeAndCycle(e)
			}
			e.central.SetDown(true)
			for range 3 {
				e.app.Worker.Push(context.Background())
			}
			daysPass(e)
			e.central.SetDown(false)
			e.central.FailImportsOf = map[string]int{"StaTe000001": after}
			for range 12 {
				probeAndCycle(e)
			}
			if n := e.app.Hub.Store.CountIssues(); n != 0 {
				t.Errorf("refused minutes after the outage: %v", refusedGroups(e))
			}
		})
	}
}

// Several saves central never answers: each push tries others of them first, so one that
// central would take by now gets its turn, and the rest are refused after a day although
// no other save is sent (review O-08).
func TestUnansweredSavesTakeTurns(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.offline()
	fail := map[string]int{}
	for i := range 4 {
		id := fmt.Sprintf("StvTe00000%d", i)
		a.json("POST", postSync, newPatient(id, fmt.Sprintf("StvEn00000%d", i), "Out", "", nil), 200)
		fail[id] = 504
	}
	e.central.FailImportsOf = fail
	e.online()
	probeAndCycle(e)
	probeAndCycle(e)
	e.central.FailImportsOf = map[string]int{"StvTe000000": 504, "StvTe000001": 504, "StvTe000002": 504}
	probeAndCycle(e)
	probeAndCycle(e)
	if e.central.Object("StvTe000003") == nil {
		t.Errorf("the save central can take now was not tried\n%s", outboxSummary(e))
	}
	if n := h.Store.CountIssues(); n != 0 {
		t.Fatalf("refused within the day: %d issues", n)
	}
	unansweredFor(e, 24*time.Hour)
	probeAndCycle(e)
	if groupWith(e, "NO_ANSWER") == nil || h.Store.CountOutbox(store.OutboxPending) != 0 {
		t.Errorf("not refused after a day: %v\n%s", refusedGroups(e), outboxSummary(e))
	}
}

// A fix of one field, as Android sends it, of a refused edit whose hub copy is central's:
// the refusal was superseded, resent and refused again, or the save came back from the
// USB stick (TestFixOfRestoredRefusalCarriesItsValues). The refused values go along, so
// none is lost when the refusal closes (review O-06).
func TestFixOfResentRefusalCarriesItsValues(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("RspTe000001", "RspEn000001", "Before", "NAT-1", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("RspTe000001", "Corrected", "NAT-9090")), 200)
	e.online()
	e.sync()
	time.Sleep(2100 * time.Millisecond) // refusal.Supersedes compares whole seconds
	e.central.SetAttribute("RspTe000001", fc.AttrLastName, "Central")
	e.sync()
	e.sync()
	if o := e.app.Hub.Index.Get("RspTe000001"); o.SyncState != store.SyncSuperseded {
		t.Fatalf("the refusal is not superseded: %s", o.SyncState)
	}
	retry(e, "r-1", groupWith(e, "E1064"))
	e.sync()
	fixNationalID(e, a, "RspTe000001")
	if got := attrOf(e.central.Object("RspTe000001"), fc.AttrLastName); got != "Central" {
		t.Errorf("central's own change was undone: last name %q", got)
	}
}

// fixNationalID sends a new national ID alone for the refused edit of te, and checks
// that central then has the whole edit (first name Corrected) and the refusal is closed.
func fixNationalID(e *env, a *client, te string) {
	e.t.Helper()
	if groupWith(e, "E1064") == nil {
		e.t.Fatalf("the edit is not refused: %v", refusedGroups(e))
	}
	a.json("POST", postSync, tesOf(map[string]any{"trackedEntity": te, "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrNationalI, "value": "NAT-77"}}}), 200)
	e.sync()
	o := e.central.Object(te)
	if attrOf(o, fc.AttrFirstName) != "Corrected" || attrOf(o, fc.AttrNationalI) != "NAT-77" {
		e.t.Errorf("central has first name %q, national ID %q; want Corrected, NAT-77 (%d issues open)",
			attrOf(o, fc.AttrFirstName), attrOf(o, fc.AttrNationalI), e.app.Hub.Store.CountIssues())
	}
	if n := e.app.Hub.Store.CountIssues(); n != 0 {
		e.t.Errorf("%d issues left after the fix", n)
	}
}

// A hub upgraded from schema 9 with a save partly accepted, resent and waiting for its
// author's login: what central took of it is not sent again over a newer value.
func TestUpgradeKeepsAcceptedPartOfResentSave(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("UpgTe000001", "UpgEn000001", "Before", "NAT-1", nil)
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	save := tesOf(personWith("UpgTe000001", "Older", ""))
	save["events"] = event("UpgEv000001", "UpgEn000001", fc.Stage2)["events"]
	a.json("POST", postSync, save, 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	e.central.RevokeTokensOf("nurse_a")
	retry(e, "r-1", groupWith(e, "E1095"))
	e.sync()
	b.json("POST", postSync, tesOf(personWith("UpgTe000001", "NewerByB", "")), 200)
	for _, q := range []string{`ALTER TABLE outbox_objects DROP COLUMN state`, `ALTER TABLE outbox DROP COLUMN unanswered_at`,
		`ALTER TABLE outbox DROP COLUMN unanswered_secs`, `PRAGMA user_version = 9`} {
		if _, err := e.app.Hub.Store.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.stop()
	e.start()
	e.web("nurse_b").login()
	e.online()
	e.web("nurse_a").login()
	e.sync()
	e.sync()
	if e.central.Object("UpgEv000001") == nil {
		t.Errorf("the resent event did not reach central\n%s", outboxSummary(e))
	}
	if got := attrOf(e.central.Object("UpgTe000001"), fc.AttrFirstName); got != "NewerByB" {
		t.Errorf("central has %q again, want the newer NewerByB", got)
	}
}

// A new record refused in two saves, one discarded: the other can be discarded too when
// the outbox has long dropped the save that created the record.
func TestDiscardOfSecondRefusalAfterFirstIsPruned(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("AloTe000001", "Reg", "NAT-9090")), 200)
	b.json("POST", postSync, tesOf(map[string]any{"trackedEntity": "AloTe000001", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrLastName, "value": "ByB"}}}), 200)
	e.central.Users["nurse_b"].OrgUnits = []string{fc.OtherFacility}
	e.online()
	if err := e.app.Worker.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.central.Users["nurse_b"].OrgUnits = []string{fc.Facility}
	e.sync()
	discardInstruction(e, "d-1", groupWith(e, "E1064"), "")
	e.sync()
	if _, err := h.Store.DB().Exec(`UPDATE outbox SET sent_at=? WHERE state='discarded'`,
		time.Now().Add(-store.SentOutboxKept-24*time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	e.sync()
	if n := h.Store.CountOutbox(store.OutboxDiscarded); n != 0 {
		t.Fatalf("the discarded save was not pruned: %d", n)
	}
	discardInstruction(e, "d-2", groupWith(e, "E1000"), "")
	e.sync()
	e.sync()
	if o := h.Index.Get("AloTe000001"); !o.Deleted || h.Store.CountIssues() != 0 {
		t.Errorf("not discarded: deleted=%v %s, %d issues", o.Deleted, o.SyncState, h.Store.CountIssues())
	}
}

// A registration entered again whole, with the error corrected, before the hub was
// online: the first is refused, and all of the second reaches central. Its enrollment
// and event do not wait for the person they are sent with.
func TestCorrectedRegistrationInSameOutageIsSentWhole(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	reg := func(nat string) map[string]any {
		return newPatient("FixTe000001", "FixEn000001", "One", nat, map[string]string{"FixEv000001": fc.Stage1})
	}
	a.json("POST", postSync, reg("NAT-9090"), 200)
	a.json("POST", postSync, reg("NAT-9999"), 200)
	e.online()
	e.sync()
	e.sync()
	for _, uid := range []string{"FixTe000001", "FixEn000001", "FixEv000001"} {
		if e.central.Object(uid) == nil {
			t.Errorf("%s is not on central", uid)
		}
	}
	if n := e.app.Hub.Store.CountIssues(); n != 0 {
		t.Errorf("%d issues left: %v\n%s", n, refusedGroups(e), outboxSummary(e))
	}
}

// Central may have taken a save it never answered. When it then does not show the record
// to the author (no access), a Discard keeps the refusal: a tombstone would take a live
// record from every user (reviews R-47, O-08). Once central refuses the save, it goes.
func TestDiscardOfUnansweredSaveIsNoTombstone(t *testing.T) {
	e := newEnv(t)
	var lose atomic.Bool
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lose.Load() && r.Method == "POST" && r.URL.Path == "/api/tracker" {
			e.central.ServeHTTP(httptest.NewRecorder(), r) // imported, and the answer lost
			w.WriteHeader(504)
			return
		}
		e.central.ServeHTTP(w, r)
	})
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.offline()
	a.json("POST", postSync, tesOf(personWith("ImpTe000001", "One", "NAT-1")), 200)
	e.online()
	lose.Store(true)
	probeAndCycle(e)
	unansweredFor(e, 24*time.Hour)
	probeAndCycle(e)
	lose.Store(false)
	g := groupWith(e, "NO_ANSWER")
	if g == nil || e.central.Object("ImpTe000001") == nil {
		t.Fatalf("not refused as unanswered, or not on central: %v", refusedGroups(e))
	}
	e.central.Hide("ImpTe000001")
	discardInstruction(e, "d-1", g, "")
	e.sync()
	if o := h.Index.Get("ImpTe000001"); o.Deleted || h.Store.CountIssues() == 0 {
		t.Errorf("the hub's copy is deleted=%v, %d issues; want it kept refused", o.Deleted, h.Store.CountIssues())
	}
	// Resent, central answers: a duplicate. Now it is known not to be on central.
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-1", nil)
	retry(e, "r-1", groupWith(e, "NO_ANSWER"))
	e.sync()
	discardInstruction(e, "d-2", groupWith(e, "E1064"), "")
	e.sync()
	e.sync()
	if o := h.Index.Get("ImpTe000001"); !o.Deleted {
		t.Errorf("a save central refused is not discarded: %s, %v", o.SyncState, refusedGroups(e))
	}
}

// Refused again for a reason that stays open, the issue on central says the new reason
// (review O-13).
func TestRefusedAgainIsReportedAgain(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("AgnTe000001", "AgnEn000001", "Again", "NAT-4141", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("AgnTe000001", "Again", "NAT-9090")), 200)
	e.online()
	e.sync()
	keys := issueKeys(e)
	e.central.Users["nurse_a"].OrgUnits = []string{fc.OtherFacility}
	retry(e, "r-1", groupWith(e, "E1064"))
	e.sync()
	if got := issueKeys(e); len(keys) != 1 || len(got) != 1 || got[0] != keys[0] {
		t.Fatalf("issues on central %v, were %v; want the same one", got, keys)
	}
	if b := fmt.Sprint(e.central.DataStoreValue("facility-hub-issues", keys[0])["error"]); !strings.Contains(b, "E1000") {
		t.Errorf("central still has the first reason: %s", b)
	}
}

// A cycle that ends early, because central cuts off the push or the pull, still sends the
// heartbeat while central answers: managers took such a hub for one switched off (review
// O-08).
func TestHeartbeatGoesWhenCycleFails(t *testing.T) {
	e := newEnv(t)
	var cut atomic.Bool
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cut.Load() && r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/tracker/") {
			panic(http.ErrAbortHandler)
		}
		e.central.ServeHTTP(w, r)
	})
	e.setup()
	e.web("nurse_a").login()
	e.sync()
	beat := func() any { return e.central.DataStoreValue("facility-hub-status", e.app.Hub.HubID())["time"] }
	before := beat()
	cut.Store(true)
	time.Sleep(1100 * time.Millisecond) // the heartbeat's time may be in whole seconds
	e.app.Hub.Monitor.Probe(context.Background(), e.cSrv.URL)
	if err := e.app.Worker.Cycle(context.Background()); err == nil {
		t.Fatal("the cycle did not fail")
	}
	if after := beat(); before == nil || after == before {
		t.Errorf("no heartbeat from the failed cycle: %v, was %v", after, before)
	}
}

// Whichever request central cuts off or never answers, and wherever that ends the cycle,
// the heartbeat goes (review O-08).
func TestHeartbeatGoesWhateverIsCut(t *testing.T) {
	for _, how := range []string{"cut off", "no answer"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			var mu sync.Mutex
			seen, target := map[string]bool{}, ""
			e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req := r.Method + " " + r.URL.Path
				mu.Lock()
				seen[req] = true
				hit := req == target
				mu.Unlock()
				if !hit {
					e.central.ServeHTTP(w, r)
					return
				}
				if how == "no answer" {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Content-Length", "1000")
				w.Write([]byte(`{"instances":[`))
			})
			e.setup()
			h := e.app.Hub
			h.Cfg.AccessRefreshInterval = 0 // every cycle
			a := e.web("nurse_a")
			a.login()
			e.sync()
			status := "PUT /api/dataStore/facility-hub-status/" + h.HubID()
			n := 0
			save := func() { // one save of each kind waits
				n++
				e.offline()
				a.json("POST", postSync, newPatient(fmt.Sprintf("CutTe%06d", n), fmt.Sprintf("CutEn%06d", n), "Cut", "", nil), 200)
				mustPutValue(t, a, fc.AggDeNum, fmt.Sprint(n))
				a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
				h.Store.MarkAggFormStale(aggregate.FormKey{DataSet: fc.AggDataSet, Period: time.Now().Format("200601"),
					OrgUnit: fc.Facility, AOC: fc.AggCOC}.String())
				e.online()
			}
			save()
			mu.Lock()
			clear(seen)
			mu.Unlock()
			e.sync()
			mu.Lock()
			steps := slices.Sorted(maps.Keys(seen))
			mu.Unlock()
			for _, step := range steps {
				if step == status || step == "GET /api/system/ping" {
					continue
				}
				save()
				mu.Lock()
				target = step
				delete(seen, status)
				mu.Unlock()
				err := e.app.Worker.Cycle(context.Background())
				mu.Lock()
				if !seen[status] {
					t.Errorf("%s: no heartbeat (the cycle: %v)", step, err)
				}
				target = ""
				mu.Unlock()
				e.app.Worker.Cycle(context.Background())
			}
			if len(steps) < 10 {
				t.Errorf("only %d requests in a cycle: %v", len(steps), steps)
			}
		})
	}
}

// Central fails on many saves in one push: whether it answers other requests is asked
// once, not for each.
func TestFailingSavesAskCentralOnce(t *testing.T) {
	e := newEnv(t)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		a.json("POST", postSync, newPatient("FlgTe00000"+n, "FlgEn00000"+n, "Waits", "", nil), 200)
	}
	mustPutValue(t, a, fc.AggDeNum, "7")
	mustPutValue(t, a, fc.AggDeInt, "8")
	e.online()
	e.central.FailPaths = map[string]int{"/api/tracker": 500, "/api/dataValues": 500}
	asked := func() int {
		return e.central.RequestCount("GET /api/system/info") + e.central.RequestCount("GET /api/system/ping")
	}
	for range 2 { // a push does not go by the answer of the one before
		before := asked()
		e.app.Worker.Push(t.Context())
		if n := asked() - before; n != 2 {
			t.Errorf("%d requests besides the saves, want one ping and one system/info", n)
		}
	}
	if n := e.app.Hub.Store.CountOutbox(store.OutboxPending); n != 7 {
		t.Errorf("%d saves wait, want all 7", n)
	}
}

// An outage that begins during a push refuses nothing, though central answered other
// requests earlier in that push.
func TestOutageDuringPushRefusesNothing(t *testing.T) {
	e := newEnv(t)
	var failing atomic.Bool
	var posts atomic.Int32
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() && r.URL.Path == "/api/tracker" {
			posts.Add(1)
			w.WriteHeader(500)
			return
		}
		if failing.Load() && posts.Load() > 1 && r.URL.Path != "/api/system/ping" {
			w.WriteHeader(500) // the outage begins with the second save
			return
		}
		e.central.ServeHTTP(w, r)
	})
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.offline()
	a.json("POST", postSync, newPatient("FlgTe000001", "FlgEn000001", "First", "", nil), 200)
	a.json("POST", postSync, newPatient("FlgTe000002", "FlgEn000002", "Second", "", nil), 200)
	e.online()
	if _, err := h.Store.DB().Exec(`UPDATE outbox SET unanswered_at = ?, unanswered_secs = ? WHERE seq = (SELECT max(seq) FROM outbox)`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), int((24 * time.Hour).Seconds())); err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	e.app.Worker.Push(t.Context())
	if posts.Load() != 2 {
		t.Fatalf("%d saves sent, want both", posts.Load())
	}
	if n := h.Store.CountIssues(); n != 0 {
		t.Errorf("the outage refused a save: %d issues", n)
	}
}
