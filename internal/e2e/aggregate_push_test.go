package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/aggregate"
	"github.com/dhis2/facility-hub/internal/central"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/store"
)

const notePath = "/api/tracker/events/SeedEv00001/note"

// formOf are the parameters that name this month's form of the fake's data set.
func formOf(pe string) url.Values {
	return url.Values{"ds": {fc.AggDataSet}, "pe": {pe}, "ou": {fc.Facility}}
}

// putValue enters a value in this month's form, as the Aggregate Data Entry app does.
func putValue(c *client, de, v string) (int, []byte) {
	q := formOf(time.Now().Format("200601"))
	q.Set("de", de)
	q.Set("co", fc.AggCOC)
	q.Set("value", v)
	return c.do("POST", "/api/dataValues?"+q.Encode(), nil)
}

func mustPutValue(t *testing.T, c *client, de, v string) {
	t.Helper()
	if st, b := putValue(c, de, v); st/100 != 2 {
		t.Fatalf("value %s=%s: %d %s", de, v, st, b)
	}
}

// valueOnCentral is what this month's form holds on central.
func valueOnCentral(e *env, de string) string {
	v, _, _ := e.central.AggValue(time.Now().Format("200601"), de, fc.AggCOC, fc.AggCOC)
	return v
}

// notesOnCentral counts the notes of the event the tests write to.
func notesOnCentral(e *env) int {
	notes, _ := e.central.Object("SeedEv00001")["notes"].([]any)
	return len(notes)
}

// An HTML page answered to a data value or a note, whatever its status, says nothing
// about it (review O-09): neither marked sent nor refused, it goes again and reaches
// central.
func TestForeignAnswersToValuesAndNotes(t *testing.T) {
	for _, status := range []int{200, 403, 404} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.sync()
			e.offline()
			mustPutValue(t, a, fc.AggDeNum, "7")
			e.central.FailHTML = map[string]int{"/api/dataValues": status}
			check := func(what string) {
				t.Helper()
				e.online()
				e.sync()
				if n, r := h.Store.CountOutbox(store.OutboxPending), h.Store.CountIssues(); n != 1 || r != 0 {
					t.Fatalf("%s answered with a page: %d pending, %d refusals; want 1 and 0", what, n, r)
				}
				e.central.FailHTML = nil
				e.sync()
				if n, r := h.Store.CountOutbox(store.OutboxPending), h.Store.CountIssues(); n != 0 || r != 0 {
					t.Fatalf("%s, central back: %d pending, %d refusals", what, n, r)
				}
			}
			check("a value")
			if v := valueOnCentral(e, fc.AggDeNum); v != "7" {
				t.Errorf("the value on central is %q", v)
			}
			e.offline()
			a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
			e.central.FailHTML = map[string]int{notePath: status}
			check("a note")
			if n := notesOnCentral(e); n != 1 {
				t.Errorf("%d notes on central", n)
			}
		})
	}
}

// After a day of such pages the value and the note are refused, not marked sent, so
// they do not hold up the saves after them for ever (as for tracker saves).
func TestValuesAndNotesRefusedAfterADayOfForeignAnswers(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	mustPutValue(t, a, fc.AggDeNum, "7")
	a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
	e.central.FailHTML = map[string]int{"/api/dataValues": 200, notePath: 200}
	e.online()
	e.sync()
	unansweredFor(e, 24*time.Hour)
	e.sync()
	if n, sent := h.Store.CountOutbox(store.OutboxRejected), h.Store.CountOutbox(store.OutboxSynced); n != 2 || sent != 0 {
		t.Errorf("after a day of pages: %d refused, %d marked sent; want 2 and 0", n, sent)
	}
	if n := h.Store.CountIssues(); n != 2 {
		t.Errorf("%d refusals recorded, want 2", n)
	}
}

// A refusal cut off on its way is asked for again, so it is recorded with central's
// reason (review O-10).
func TestCutRefusalOfValueAndNoteAskedAgain(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	mustPutValue(t, a, fc.AggDeNum, "7")
	a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
	e.central.Approve(fc.AggDataSet, time.Now().Format("200601"))
	e.central.SoftDelete("SeedEv00001")
	e.central.CutResponse = map[string]int{"POST /api/dataValues": 1, "POST " + notePath: 1}
	e.online()
	for i, want := range []int{2, 0} { // a cut answer does not stop the push: central answers others
		e.app.Worker.Push(context.Background())
		if n := h.Store.CountOutbox(store.OutboxPending); n != want {
			t.Fatalf("push %d: %d pending, want %d", i+1, n, want)
		}
	}
	rows, err := h.Store.UnresolvedIssues(10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("%d refusals (%v), want 2", len(rows), err)
	}
	reasons := string(rows[0].Error) + string(rows[1].Error)
	for _, code := range []string{"E2017", "E1005"} {
		if !strings.Contains(reasons, code) {
			t.Errorf("no refusal with central's code %s", code)
		}
	}
}

// A form cut off on its way, or a page in its place, does not replace the copy the hub
// holds, and the form is fetched again at the next cycle (review O-10). An approved
// form whose copy broke could be edited offline.
func TestBrokenFormAnswerKeepsStoredForm(t *testing.T) {
	const forms = "/api/42/dataEntry/dataValues"
	for name, breakIt := range map[string]func(*fc.Central){
		"cut off": func(c *fc.Central) { c.CutResponse = map[string]int{"GET " + forms: 1} },
		"a page":  func(c *fc.Central) { c.FailHTML = map[string]int{forms: 200} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			pe := time.Now().Format("200601")
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.central.SetAggValue(pe, fc.AggDeNum, fc.AggCOC, fc.AggCOC, "11", "someone")
			e.central.Approve(fc.AggDataSet, pe)
			e.sync()
			key := aggregate.FormKey{DataSet: fc.AggDataSet, Period: pe, OrgUnit: fc.Facility, AOC: fc.AggCOC}.String()
			h.Store.MarkAggFormStale(key)
			breakIt(e.central)
			if err := e.app.Worker.Cycle(context.Background()); err == nil {
				t.Error("the cycle reports nothing")
			}
			e.central.FailHTML = nil
			f, err := h.Store.GetAggForm(key)
			if err != nil || f == nil || !json.Valid(f.Body) || !f.Stale {
				t.Fatalf("the stored form after a broken answer is not the old one, to be fetched again (%v)", err)
			}
			e.offline()
			if st, b := a.do("GET", "/api/dataEntry/dataValues?"+formOf(pe).Encode(), nil); st != 200 {
				t.Errorf("the form offline: %d %s", st, b)
			}
			if st, _ := putValue(a, fc.AggDeNum, "99"); st != http.StatusConflict {
				t.Errorf("an edit of the approved form: %d, want 409", st)
			}
			e.online()
			e.sync()
			if f, _ := h.Store.GetAggForm(key); f == nil || f.Stale {
				t.Error("the form was not fetched again")
			}
		})
	}
}

// A stored form the hub cannot read (one stored cut off by an earlier release) takes no
// edits: its lock is not known.
func TestUnreadableStoredFormTakesNoEdits(t *testing.T) {
	e := newEnv(t)
	pe := time.Now().Format("200601")
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	k := aggregate.FormKey{DataSet: fc.AggDataSet, Period: pe, OrgUnit: fc.Facility, AOC: fc.AggCOC}
	if err := h.Store.PutAggForm(&store.AggForm{Key: k.String(), DataSet: k.DataSet, Period: k.Period, OrgUnit: k.OrgUnit, AOC: k.AOC,
		Body: []byte(`{"dataValues":[`), FetchedAt: store.Now()}); err != nil {
		t.Fatal(err)
	}
	e.offline()
	if st, _ := putValue(a, fc.AggDeNum, "99"); st != http.StatusConflict {
		t.Errorf("an edit of a form whose lock cannot be read: %d, want 409", st)
	}
}

// A programme whose pages, or a user whose list of forms, are always cut off keeps the
// copies the hub holds and is reported, and the rest of the cycle goes on: the other
// programmes, the data values and the heartbeat (review O-10).
func TestCutPullAndAccessAnswersEndNoCycle(t *testing.T) {
	e := newEnv(t)
	cutProgramme, cutMetadata := false, false
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (cutProgramme && r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/tracker/") && strings.Contains(r.URL.RawQuery, fc.ProgramHIV)) ||
			(cutMetadata && r.URL.Path == "/api/42/dataEntry/metadata") {
			w.Header().Set("Content-Length", "1000")
			w.Write([]byte(`{"instances":[`))
			return
		}
		e.central.ServeHTTP(w, r)
	})
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	pe := time.Now().Format("200601")
	key := aggregate.FormKey{DataSet: fc.AggDataSet, Period: pe, OrgUnit: fc.Facility, AOC: fc.AggCOC}.String()
	cycle := func(what, value string) error {
		t.Helper()
		h.Store.SetPrivate("last_pull", "")
		delete(e.central.DataStore["facility-hub-status"], h.HubID())
		e.central.SetAggValue(pe, fc.AggDeNum, fc.AggCOC, fc.AggCOC, value, "someone")
		h.Store.MarkAggFormStale(key)
		err := e.app.Worker.Cycle(context.Background())
		if central.IsNetwork(err) {
			t.Errorf("%s: the cycle ended: %v", what, err)
		}
		if h.Store.Private("last_pull") == "" {
			t.Errorf("%s: the pull did not go on", what)
		}
		if e.central.DataStore["facility-hub-status"][h.HubID()] == nil {
			t.Errorf("%s: no heartbeat", what)
		}
		var form aggregate.Form
		if f, err := h.Store.GetAggForm(key); err != nil || f == nil || json.Unmarshal(f.Body, &form) != nil {
			t.Fatalf("%s: no form (%v)", what, err)
		}
		if v, _ := form.Value(fc.AggDeNum, fc.AggCOC); v != value {
			t.Errorf("%s: the hub holds the value %q, want %q", what, v, value)
		}
		return err
	}
	cutProgramme = true
	if err := cycle("a programme cut off", "11"); err == nil {
		t.Error("the cycle does not report the programme")
	}
	cutProgramme, cutMetadata = false, true
	h.Cfg.AccessRefreshInterval = 0 // every cycle
	u, _ := h.Store.UserByName("nurse_a")
	if err := h.RefreshAccess(context.Background(), u.ID); err != nil {
		t.Errorf("a user's forms cut off fail the whole access refresh: %v", err)
	}
	cycle("a user's forms cut off", "12")
	if acc := h.AggAccess(u.ID); acc == nil || acc.DataSets[fc.AggDataSet] == nil {
		t.Error("the user's aggregate access is gone")
	}
}

// Edits and completions that wait for an edit whose author must log in are not work
// for the push: online, the hub passes requests to central again (review O-14, R-21).
func TestStuckAggregateEditEndsLocalMode(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(*testing.T, *client)
	}{
		{"the same cell", func(t *testing.T, b *client) { mustPutValue(t, b, fc.AggDeNum, "8") }},
		// The completion's latest earlier entry is pushed; the stuck one is before it.
		{"another cell and the form's completion", func(t *testing.T, b *client) {
			mustPutValue(t, b, fc.AggDeReq, "8")
			b.json("POST", "/api/dataEntry/dataSetCompletion", map[string]any{"dataSet": fc.AggDataSet,
				"period": time.Now().Format("200601"), "orgUnit": fc.Facility, "completed": true}, 200)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			h := e.app.Hub
			a, b := e.web("nurse_a"), e.web("clerk_c")
			a.login()
			b.login()
			e.sync()
			e.offline()
			mustPutValue(t, a, fc.AggDeNum, "7")
			c.then(t, b)
			e.central.RevokeTokensOf("nurse_a")
			e.online()
			e.sync()
			if n := h.Store.CountOutbox(store.OutboxPending); n != 2 {
				t.Fatalf("%d entries wait, want the nurse's and the one behind it", n)
			}
			if !h.PassThrough() {
				t.Error("the push can send nothing, and the hub still answers instead of central")
			}
			a.login()
			e.sync()
			if n := h.Store.CountOutbox(store.OutboxPending); n != 0 {
				t.Errorf("after the nurse's login %d entries wait", n)
			}
		})
	}
}

// A page answered on one path holds up neither the saves of other kinds nor the day
// after which each value is refused (review O-09).
func TestForeignAnswersToValuesHoldUpNothingElse(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	mustPutValue(t, a, fc.AggDeNum, "7")
	mustPutValue(t, a, fc.AggDeInt, "8")
	mustPutValue(t, a, fc.AggDeReq, "9")
	a.json("POST", postSync, newPatient("ForTe000001", "ForEn000001", "Tracker", "", nil), 200)
	e.central.FailHTML = map[string]int{"/api/dataValues": 403}
	e.online()
	e.sync()
	if e.central.Object("ForTe000001") == nil {
		t.Error("the patient waits behind the data values")
	}
	if n := h.Store.CountOutbox(store.OutboxPending); n != 3 {
		t.Errorf("%d entries wait, want the three values", n)
	}
	unansweredFor(e, 24*time.Hour)
	e.sync()
	if n, r := h.Store.CountOutbox(store.OutboxPending), h.Store.CountIssues(); n != 0 || r != 3 {
		t.Errorf("after a day: %d wait and %d are refused, want 0 and 3", n, r)
	}
}

// While a user's own edit waits behind a colleague's, the hub keeps answering that user
// for that cell and form: they see their value, and a correction replaces it. Sent to
// central, the correction would be overwritten by the older edit (review O-14).
func TestOwnWaitingEditIsCorrectedOnTheHub(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	pe := time.Now().Format("200601")
	a, b := e.web("nurse_a"), e.web("clerk_c")
	a.login()
	b.login()
	e.sync()
	complete := func(completed bool) {
		t.Helper()
		b.json("POST", "/api/dataEntry/dataSetCompletion", map[string]any{"dataSet": fc.AggDataSet,
			"period": pe, "orgUnit": fc.Facility, "completed": completed}, 200)
	}
	e.offline()
	mustPutValue(t, a, fc.AggDeNum, "7")
	mustPutValue(t, a, fc.AggDeReq, "1")
	mustPutValue(t, b, fc.AggDeNum, "8")
	complete(true)
	e.central.RevokeTokensOf("nurse_a")
	e.online()
	e.sync()
	if !h.PassThrough() {
		t.Fatal("the hub still answers everything itself")
	}
	seen := func() string {
		t.Helper()
		st, body := b.do("GET", "/api/dataEntry/dataValues?"+formOf(pe).Encode(), nil)
		var form aggregate.Form
		if err := json.Unmarshal(body, &form); st != 200 || err != nil {
			t.Fatalf("the form: %d %v", st, err)
		}
		v, _ := form.Value(fc.AggDeNum, fc.AggCOC)
		return v
	}
	if v := seen(); v != "8" {
		t.Errorf("the clerk sees %q, want their own waiting 8", v)
	}
	// A cell in which nothing of the clerk's waits goes to central at once.
	mustPutValue(t, b, fc.AggDeInt, "5")
	if v := valueOnCentral(e, fc.AggDeInt); v != "5" {
		t.Errorf("another cell on central is %q, want 5", v)
	}
	mustPutValue(t, b, fc.AggDeNum, "9")
	complete(false)
	if v := seen(); v != "9" {
		t.Errorf("after the correction the clerk sees %q, want 9", v)
	}
	e.sync()
	a.login()
	e.sync()
	e.sync()
	if n, r := h.Store.CountOutbox(store.OutboxPending), h.Store.CountIssues(); n != 0 || r != 0 {
		t.Errorf("%d entries wait and %d are refused, want none", n, r)
	}
	if v := valueOnCentral(e, fc.AggDeNum); v != "9" {
		t.Errorf("the clerk's last value was 9, central ends with %q", v)
	}
	if e.central.Complete(fc.AggDataSet, pe, fc.AggCOC) {
		t.Error("the clerk reopened the form, central ends with it completed")
	}
}

// A value and a note central never answers hold up neither the other saves, the pulls
// nor the heartbeat, and are refused after a day of that, not before (review O-08).
func TestUnansweredValueAndNoteHoldUpNothing(t *testing.T) {
	for _, mode := range []string{"504", "no answer", "cut off"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			var broken atomic.Bool
			e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if broken.Load() && r.Method == "POST" && (r.URL.Path == "/api/dataValues" || r.URL.Path == notePath) {
					switch mode {
					case "504":
						w.WriteHeader(http.StatusGatewayTimeout)
						return
					case "cut off":
						w.Header().Set("Content-Length", "1000")
						w.Write([]byte(`{"httpStatus":`))
						return
					}
					panic(http.ErrAbortHandler)
				}
				e.central.ServeHTTP(w, r)
			})
			e.setup()
			h := e.app.Hub
			a := e.web("nurse_a")
			a.login()
			e.sync()
			e.offline()
			mustPutValue(t, a, fc.AggDeNum, "7")
			a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
			a.json("POST", postSync, newPatient("AftTe000001", "AftEn000001", "After", "", nil), 200)
			broken.Store(true)
			e.online()
			e.central.Seed("NewTe000001", "NewEn000001", "OnCentral", "", nil)
			delete(e.central.DataStore["facility-hub-status"], h.HubID())
			cycle := func() {
				t.Helper()
				h.Monitor.Probe(context.Background(), e.cSrv.URL)
				if err := e.app.Worker.Cycle(context.Background()); err != nil {
					t.Errorf("the cycle failed: %v", err)
				}
			}
			cycle()
			if e.central.Object("AftTe000001") == nil {
				t.Error("the save after them did not reach central")
			}
			if h.Index.Get("NewTe000001") == nil {
				t.Error("nothing was pulled")
			}
			if e.central.DataStoreValue("facility-hub-status", h.HubID()) == nil {
				t.Error("no heartbeat was sent")
			}
			for range 5 {
				cycle()
			}
			if n := h.Store.CountIssues(); n != 0 {
				t.Fatalf("refused within the day: %d issues", n)
			}
			unansweredFor(e, 24*time.Hour)
			cycle()
			open, err := h.Refusals.Open()
			if err != nil || len(open.All) != 2 || h.Store.CountOutbox(store.OutboxPending) != 0 {
				t.Fatalf("not refused after a day: %+v %v\n%s", open, err, outboxSummary(e))
			}
			for _, is := range open.All {
				if !is.Why.Codes()["NO_ANSWER"] || (is.Why.Edit == nil && is.Why.Note == nil) {
					t.Errorf("refused as %+v, want NO_ANSWER with what was entered", is.Why)
				}
			}
			// A manager's resend, once central answers again, brings both there.
			broken.Store(false)
			if _, err := h.Refusals.Resend(open.All, 0); err != nil {
				t.Fatal(err)
			}
			cycle()
			if v, n := valueOnCentral(e, fc.AggDeNum), notesOnCentral(e); v != "7" || n != 1 {
				t.Errorf("after the resend central has the value %q and %d notes", v, n)
			}
		})
	}
}

// However long an outage is, it refuses no value and no note: neither when central
// answers nothing, nor when only its ping does and the rest fails or is a page.
func TestOutageRefusesNoValueOrNote(t *testing.T) {
	for name, answer := range map[string]func(w http.ResponseWriter, r *http.Request) bool{
		"no answer": func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) },
		"500 to all but the ping": func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/system/ping" {
				w.WriteHeader(500)
			}
			return r.URL.Path != "/api/system/ping"
		},
		"a page to all but the ping": func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/system/ping" {
				w.WriteHeader(403)
				w.Write([]byte("<html>maintenance</html>"))
			}
			return r.URL.Path != "/api/system/ping"
		},
	} {
		for _, kind := range []string{"value", "note"} {
			t.Run(name+", "+kind, func(t *testing.T) {
				e := newEnv(t)
				var down atomic.Bool
				e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !down.Load() || !answer(w, r) {
						e.central.ServeHTTP(w, r)
					}
				})
				e.setup()
				h := e.app.Hub
				a := e.web("nurse_a")
				a.login()
				e.sync()
				e.offline()
				if kind == "value" {
					mustPutValue(t, a, fc.AggDeNum, "7")
				} else {
					a.json("POST", notePath, map[string]any{"value": "seen offline"}, 200)
				}
				e.online()
				down.Store(true)
				for range 30 { // an hour at most counts for each, if any does
					e.app.Worker.Push(context.Background())
					daysPass(e)
				}
				if n, p := h.Store.CountIssues(), h.Store.CountOutbox(store.OutboxPending); n != 0 || p != 1 {
					t.Fatalf("%d issues, %d pending; want 0 and 1", n, p)
				}
				down.Store(false)
				e.online()
				e.sync()
				if n := h.Store.CountOutbox(store.OutboxSynced); n != 1 {
					t.Errorf("after the outage it did not reach central\n%s", outboxSummary(e))
				}
			})
		}
	}
}

// A correction of a waiting value has a day of its own: it was not tried yet.
func TestCorrectedValueGetsItsOwnDay(t *testing.T) {
	e := newEnv(t)
	e.setup()
	h := e.app.Hub
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.offline()
	mustPutValue(t, a, fc.AggDeNum, "7")
	e.central.FailPaths = map[string]int{"/api/dataValues": 500}
	e.online()
	e.sync()
	unansweredFor(e, 24*time.Hour)
	e.offline()
	mustPutValue(t, a, fc.AggDeNum, "8")
	e.online()
	e.sync()
	if n, r := h.Store.CountOutbox(store.OutboxPending), h.Store.CountIssues(); n != 1 || r != 0 {
		t.Errorf("the correction at its first try: %d pending, %d refused; want 1 and 0", n, r)
	}
}

// A page a proxy answers, whatever its status, says nothing about what a user may enter
// or whether a form is locked: the hub keeps what it holds. DHIS2's own refusal counts.
func TestOnlyCentralTakesFormsAway(t *testing.T) {
	const metadata, forms = "/api/42/dataEntry/metadata", "/api/42/dataEntry/dataValues"
	for _, status := range []int{403, 404} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			e := newEnv(t)
			e.setup()
			h := e.app.Hub
			e.web("nurse_a").login()
			u, _ := h.Store.UserByName("nurse_a")
			has := func() bool {
				t.Helper()
				if err := h.RefreshAccess(context.Background(), u.ID); err != nil {
					t.Fatal(err)
				}
				acc := h.AggAccess(u.ID)
				return acc != nil && acc.DataSets[fc.AggDataSet] != nil
			}
			e.central.FailHTML = map[string]int{metadata: status}
			if !has() {
				t.Error("a page took the user's aggregate access away")
			}
			e.central.FailHTML = nil
			e.central.FailPaths = map[string]int{metadata: status}
			if has() {
				t.Error("the access stays after central's own refusal")
			}
		})
	}
	t.Run("a form", func(t *testing.T) {
		e := newEnv(t)
		pe := time.Now().Format("200601")
		e.setup()
		h := e.app.Hub
		a := e.web("nurse_a")
		a.login()
		e.central.SetAggValue(pe, fc.AggDeNum, fc.AggCOC, fc.AggCOC, "11", "someone")
		e.sync()
		key := aggregate.FormKey{DataSet: fc.AggDataSet, Period: pe, OrgUnit: fc.Facility, AOC: fc.AggCOC}.String()
		locked := func() bool {
			t.Helper()
			h.Store.MarkAggFormStale(key)
			e.app.Worker.Cycle(context.Background())
			f, err := h.Store.GetAggForm(key)
			var form aggregate.Form
			if err != nil || f == nil || json.Unmarshal(f.Body, &form) != nil {
				t.Fatalf("no form (%v)", err)
			}
			return form["lockStatus"] == aggregate.Locked
		}
		e.central.FailHTML = map[string]int{forms: 409}
		if locked() {
			t.Error("a page locked the form")
		}
		e.central.FailHTML = nil
		e.central.FailPaths = map[string]int{forms: 409}
		if !locked() {
			t.Error("central's own 409 did not lock the form")
		}
	})
}
