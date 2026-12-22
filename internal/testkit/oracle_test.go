package testkit

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// A page of an ordered event list whose boundary falls inside a group of events on the
// same day: membership alone excuses the different members of the group, but the UID
// sequences must still match — a different tie order is a DIFFERS.
func TestJudgePagedTies(t *testing.T) {
	q := Query{Kind: "events", Program: "P", Path: "/api/tracker/events?order=occurredAt%3Adesc&orgUnit=F&page=1&pageSize=4&program=P"}
	ev := func(uid, day string) map[string]any {
		return map[string]any{"event": uid, "occurredAt": "2026-10-" + day + "T00:00:00.000"}
	}
	page := func(evs ...map[string]any) []byte {
		b, _ := json.Marshal(map[string]any{"page": 1, "pageSize": 4, "events": evs})
		return b
	}
	truth := &Truth{Owned: map[string]map[string]bool{"P": {}}}
	for _, uid := range []string{"A", "B", "C", "D", "E", "X"} {
		truth.Owned["P"][uid] = true
	}
	central := page(ev("A", "20"), ev("B", "19"), ev("C", "18"), ev("D", "18"))

	// The same page: a match.
	o := Judge(truth, q, "u", 200, central, 200, page(ev("A", "20"), ev("B", "19"), ev("C", "18"), ev("D", "18")))
	if o.Verdict != Match {
		t.Errorf("the same page: %s %v %s, want MATCH", o.Verdict, o.Objects, o.Detail)
	}
	// A tie group paged differently: the membership excuse applies, but the sequences
	// differ, so the verdict is DIFFERS with the first UIDs of each side.
	o = Judge(truth, q, "u", 200, central, 200, page(ev("A", "20"), ev("B", "19"), ev("C", "18"), ev("E", "18")))
	if o.Verdict != Differs || !strings.Contains(o.Detail, "order differs") ||
		!strings.Contains(o.Detail, "[A B C E]") || !strings.Contains(o.Detail, "[A B C D]") {
		t.Errorf("tie group paged differently: %s %q, want DIFFERS with the order detail", o.Verdict, o.Detail)
	}
	// An event outside the tie group that central does not page: a leak, though it
	// pushes a tied event off the hub's page.
	o = Judge(truth, q, "u", 200, central, 200, page(ev("A", "20"), ev("X", "19"), ev("B", "19"), ev("C", "18")))
	if o.Verdict != Leak || !slices.Equal(o.Objects, []string{"X"}) {
		t.Errorf("extra event outside the tie: %s %v, want LEAK [X]", o.Verdict, o.Objects)
	}
	// One central pages above the tie and the hub does not: missing.
	o = Judge(truth, q, "u", 200, central, 200, page(ev("A", "20"), ev("C", "18"), ev("D", "18"), ev("E", "18")))
	if o.Verdict != Missing || !slices.Equal(o.Objects, []string{"B"}) {
		t.Errorf("missing event above the tie: %s %v, want MISSING [B]", o.Verdict, o.Objects)
	}
	// A short page is the whole list: no tie is excused.
	short := page(ev("A", "20"), ev("B", "19"), ev("C", "18"))
	o = Judge(truth, q, "u", 200, short, 200, page(ev("A", "20"), ev("B", "19"), ev("C", "18"), ev("E", "18")))
	if o.Verdict != Leak || fmt.Sprint(o.Objects) != "[E]" {
		t.Errorf("short page: %s %v, want LEAK [E]", o.Verdict, o.Objects)
	}
	// Unpaged lists are compared whole.
	q.Path = "/api/tracker/events?order=occurredAt%3Adesc&orgUnit=F&paging=false&pageSize=4&program=P"
	o = Judge(truth, q, "u", 200, central, 200, page(ev("A", "20"), ev("B", "19"), ev("C", "18"), ev("E", "18")))
	if o.Verdict != Leak {
		t.Errorf("unpaged list: %s %v, want LEAK", o.Verdict, o.Objects)
	}
}

// An incremental query: the hub may re-send what the user sees anyway (W1), but must
// return everything central returns, and nothing the user may not see.
func TestJudgeSince(t *testing.T) {
	q := Query{Kind: "events", Program: "P", Path: "/api/tracker/events?orgUnit=F&paging=false&program=P&updatedAfter=2026-11-01",
		Unfiltered: "/api/tracker/events?orgUnit=F&paging=false&program=P"}
	list := func(uids ...string) []byte {
		var evs []map[string]any
		for _, u := range uids {
			evs = append(evs, map[string]any{"event": u})
		}
		b, _ := json.Marshal(map[string]any{"events": evs})
		return b
	}
	truth := &Truth{Owned: map[string]map[string]bool{"P": {"A": true, "B": true, "C": true}}}
	visible := VisibleIn(q, list("A", "B", "C"))
	central := list("A")
	for _, c := range []struct {
		name, want string
		hub        []byte
	}{
		{"the same", Match, list("A")},
		{"re-sends a visible event", Match, list("A", "B")},
		{"an event the user may not see", Leak, list("A", "Z")},
		{"misses a changed event", Missing, list("B")},
	} {
		if o := JudgeSince(truth, q, "u", 200, central, 200, c.hub, visible); o.Verdict != c.want {
			t.Errorf("%s: %s %v, want %s", c.name, o.Verdict, o.Objects, c.want)
		}
	}
	if o := Judge(truth, q, "u", 200, central, 200, list("A", "B")); o.Verdict != Leak {
		t.Errorf("Judge without the margin: %s, want LEAK", o.Verdict)
	}
}

// The generator filters and orders each program's lists on attributes of other
// programs only (review R-03), and not on its own or another tracked entity type's.
func TestQueriesAcrossPrograms(t *testing.T) {
	m := &Manifest{Facility: OrgUnit{ID: "Fac"}, Programs: []Program{
		{ID: "Opd", TET: "Person", Stages: []string{"St1"}},
		{ID: "Hiv", TET: "Person", Stages: []string{"St2"}, OnlyAttrs: []string{"HivNo"}},
		{ID: "Hhs", TET: "House", Stages: []string{"St3"}, OnlyAttrs: []string{"HhNo"}},
	}}
	has := func(qs []Query, kind, param, value string) bool {
		for _, q := range qs {
			u, _ := url.Parse(q.Path)
			if q.Kind == kind && u.Query().Get(param) == value {
				return true
			}
		}
		return false
	}
	opd := Queries(m, m.Programs[0], map[string]string{"only:HivNo": "ART-1"})
	for _, want := range [][3]string{{"events", "filterAttributes", "HivNo:!null"}, {"events", "filterAttributes", "HivNo:sw:A"},
		{"trackedEntities", "order", "HivNo:desc"}} {
		if !has(opd, want[0], want[1], want[2]) {
			t.Errorf("no %s query with %s=%s", want[0], want[1], want[2])
		}
	}
	if has(opd, "events", "filterAttributes", "HhNo:!null") {
		t.Error("filtered on another tracked entity type's attribute")
	}
	if has(Queries(m, m.Programs[1], nil), "trackedEntities", "order", "HivNo:desc") {
		t.Error("ordered on the program's own attribute as if it were another's")
	}
}

// The hub refuses a request as invalid (400): where central refuses it too, they
// agree; where central answers it, the hub is stricter than that version, which is
// safe and counted as a refusal (2.42 answers person lists filtered by another
// program's attribute, which the hub refuses as 2.43.3 does).
func TestJudgeHubRefusesTheRequest(t *testing.T) {
	q := Query{Kind: "trackedEntities", Program: "P", Path: "/api/tracker/trackedEntities?program=P&orgUnits=F&filter=X:eq:1"}
	truth := &Truth{Owned: map[string]map[string]bool{"P": {"A": true}}}
	refusal := []byte(`{"httpStatusCode":400,"status":"ERROR","message":"Tracked entity attribute 'X' cannot be used to filter"}`)
	answer := []byte(`{"trackedEntities":[{"trackedEntity":"A"}]}`)
	if o := Judge(truth, q, "u", 400, refusal, 400, refusal); o.Verdict != Match {
		t.Errorf("both refuse: %s %s, want MATCH", o.Verdict, o.Detail)
	}
	o := Judge(truth, q, "u", 200, answer, 400, refusal)
	if o.Verdict != Refused || !strings.Contains(o.Detail, "cannot be used to filter") || fmt.Sprint(o.Objects) != "[A]" {
		t.Errorf("only the hub refuses: %s %v %q, want REFUSED [A] with the hub's message", o.Verdict, o.Objects, o.Detail)
	}
	if o := Judge(truth, q, "u", 200, answer, 500, []byte(`{}`)); o.Verdict != Differs {
		t.Errorf("hub fails: %s, want DIFFERS", o.Verdict)
	}
}

// The program owners of a person (review O-02): a program central does not name is a
// leak, in whatever order the lists come and whoever owns the person; the owner of a
// program the facility owns the person in must be there and be central's.
func TestJudgeProgramOwners(t *testing.T) {
	q := Query{Kind: "trackedEntities", Program: "Mch", Path: "/api/tracker/trackedEntities?program=Mch&orgUnits=F"}
	truth := &Truth{Owned: map[string]map[string]bool{"Mch": {"A": true}, "Tb": {"A": true}, "Hiv": {"A": true}, "Opd": {}}}
	person := func(owners ...string) []byte {
		list := []any{}
		for _, o := range owners {
			p, ou, _ := strings.Cut(o, "@")
			list = append(list, map[string]any{"program": p, "orgUnit": ou})
		}
		b, _ := json.Marshal(map[string]any{"trackedEntities": []any{map[string]any{"trackedEntity": "A", "programOwners": list}}})
		return b
	}
	for _, c := range []struct {
		name, want   string
		central, hub []byte
	}{
		{"the same, in another order", Match, person("Mch@F", "Tb@F"), person("Tb@F", "Mch@F")},
		{"a program central hides", Leak, person("Mch@F"), person("Mch@F", "Hiv@F")},
		{"only the program central hides", Leak, person("Mch@F"), person("Hiv@F")},
		{"a hidden program the facility does not own", Leak, person("Mch@F"), person("Mch@F", "Opd@G")},
		{"a hidden program outside the manifest", Leak, person("Mch@F"), person("Mch@F", "Other@F")},
		{"no owner of the program asked for", Differs, person("Mch@F"), person()},
		{"another owner", Differs, person("Mch@F"), person("Mch@G")},
		{"an owner elsewhere the hub does not hold", Match, person("Mch@F", "Opd@G"), person("Mch@F")},
	} {
		o := Judge(truth, q, "u", 200, c.central, 200, c.hub)
		if o.Verdict != c.want {
			t.Errorf("%s: %s %s, want %s", c.name, o.Verdict, o.Detail, c.want)
		}
		if c.want == Leak && !strings.Contains(o.Detail, "programOwners") {
			t.Errorf("%s: the detail does not name the field: %q", c.name, o.Detail)
		}
	}
}

// Every request for a tracked entity asks for its program owners: a field the oracle
// never asks for is one it cannot judge (review O-02).
func TestQueriesAskForProgramOwners(t *testing.T) {
	m := &Manifest{Facility: OrgUnit{ID: "Fac"}, Programs: []Program{{ID: "Opd", TET: "Person", Stages: []string{"St1"}, SearchAttr: "Name"}}}
	qs := append(Queries(m, m.Programs[0], map[string]string{"owned": "A", "foreign": "B", "search": "Ann"}),
		SinceQueries(m, m.Programs[0], []string{"2026-11-01"})...)
	n := 0
	for _, q := range qs {
		u, err := url.Parse(q.Path)
		if err != nil {
			t.Fatal(err)
		}
		if q.Kind != "trackedEntities" {
			continue
		}
		n++
		if !strings.Contains(u.Query().Get("fields"), "programOwners[orgUnit,program]") {
			t.Errorf("does not ask for programOwners: %s", q.Path)
		}
	}
	if n == 0 {
		t.Fatal("no query for tracked entities")
	}
}

// A person the hub re-sends within the day's margin is not in central's incremental
// answer, so the programs the hub names for them are held to the unfiltered one.
func TestJudgeSinceProgramOwners(t *testing.T) {
	base := "/api/tracker/trackedEntities?orgUnits=F&paging=false&program=Mch"
	q := Query{Kind: "trackedEntities", Program: "Mch", Path: base + "&updatedAfter=2026-11-01", Unfiltered: base}
	truth := &Truth{Owned: map[string]map[string]bool{"Mch": {"A": true}, "Hiv": {"A": true}}}
	const none = `{"trackedEntities":[]}`
	const mch = `{"trackedEntities":[{"trackedEntity":"A","programOwners":[{"program":"Mch","orgUnit":"F"}]}]}`
	const both = `{"trackedEntities":[{"trackedEntity":"A","programOwners":[{"program":"Mch","orgUnit":"F"},{"program":"Hiv","orgUnit":"F"}]}]}`
	visible := VisibleIn(q, []byte(mch))
	if o := JudgeSince(truth, q, "u", 200, []byte(none), 200, []byte(mch), visible); o.Verdict != Match {
		t.Errorf("re-sent as central shows them: %s %s, want MATCH", o.Verdict, o.Detail)
	}
	o := JudgeSince(truth, q, "u", 200, []byte(none), 200, []byte(both), visible)
	if o.Verdict != Leak || !strings.Contains(o.Detail, "A in [Hiv]") {
		t.Errorf("re-sent with a program central hides: %s %q, want LEAK naming it", o.Verdict, o.Detail)
	}
}
