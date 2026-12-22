package live

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/compat"
	tk "github.com/dhis2/facility-hub/internal/testkit"
)

// TestOracle asks central and the offline hub the same questions as every role and
// matrix user, and judges each answer (docs/TESTING.md). Live only: the fake does not
// implement enough of the tracker API to be an oracle.
func TestOracle(t *testing.T) {
	e := tk.Start(t)
	if !e.Live() {
		t.Skip("needs a live central (HUB_MANIFEST)")
	}
	m := e.M
	e.Setup()

	type person struct {
		name string
		c    *tk.Client
	}
	var users []person
	for role := range m.Users {
		users = append(users, person{m.Users[role].Username, e.Android(role)})
	}
	for _, mu := range m.Matrix {
		users = append(users, person{mu.Username, e.AndroidUser(mu.Username)})
	}
	sort.Slice(users, func(i, j int) bool { return users[i].name < users[j].name })
	for _, u := range users {
		u.c.Do("GET", "/api/me?fields=id", nil) // online login: registers facility staff
	}
	var writer *tk.Client
	if u, ok := m.User(tk.RoleNurse); ok {
		for _, x := range users {
			if x.name == u.Username {
				writer = x.c
			}
		}
	}
	if writer == nil && len(users) > 0 {
		writer = users[0].c
	}
	seedOrderTies(t, e, m, writer)
	e.Sync()

	var programs, tets []string
	for _, p := range m.Programs {
		programs = append(programs, p.ID)
		if !slices.Contains(tets, p.TET) {
			tets = append(tets, p.TET)
		}
	}
	var eventPrograms []string
	for _, p := range m.EventPrograms {
		eventPrograms = append(eventPrograms, p.ID)
	}
	truth, err := tk.ReadTruth(e.Central, m.Facility.ID, programs, tets, eventPrograms)
	if err != nil {
		t.Fatal(err)
	}
	var queries []tk.Query
	only := onlySamples(t, e)
	for _, p := range m.Programs {
		s := samples(t, e, p, truth)
		maps.Copy(s, only)
		queries = append(queries, tk.Queries(m, p, s)...)
	}
	for _, p := range m.EventPrograms {
		sample := ""
		for uid := range truth.Owned[p.ID] {
			if sample == "" || uid < sample {
				sample = uid
			}
		}
		queries = append(queries, tk.EventQueries(m, p, sample)...)
	}
	// Android's incremental syncs, at watermarks taken from central's own update times.
	for _, p := range m.Programs {
		queries = append(queries, tk.SinceQueries(m, p, cuts(t, e, "trackedEntities", p.ID))...)
	}
	for _, p := range m.EventPrograms {
		queries = append(queries, tk.EventSinceQueries(m, p, cuts(t, e, "events", p.ID))...)
	}
	e.Offline()

	dims := map[string]map[string]string{}
	for _, mu := range m.Matrix {
		dims[mu.Username] = mu.Dims
	}
	counts := map[string]int{}
	perUser := map[string]tally{}
	known := map[string]int{}
	var bad []tk.Outcome
	var report []tk.Outcome
	for _, u := range users {
		direct := e.Central.As(u.name, m.Password)
		var readable map[string]bool
		if namesHiddenOwners(m.DHIS2Version) {
			readable = readablePrograms(t, direct)
		}
		for _, q := range queries {
			cs, cb, err := direct.Do("GET", q.Path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if readable != nil && cs == 200 {
				cb = onlyOwnersIn(readable, cb)
			}
			hs, hb := u.c.Do("GET", q.Path, nil)
			var o tk.Outcome
			if q.Unfiltered != "" {
				vs, vb, err := direct.Do("GET", q.Unfiltered, nil)
				if err != nil {
					t.Fatal(err)
				}
				var visible map[string]map[string]any
				if vs == 200 {
					visible = tk.VisibleIn(q, vb)
				}
				o = tk.JudgeSince(truth, q, u.name, cs, cb, hs, hb, visible)
			} else {
				o = tk.Judge(truth, q, u.name, cs, cb, hs, hb)
			}
			counts[o.Verdict]++
			tl := perUser[u.name]
			switch o.Verdict {
			case tk.Match:
				tl.Match++
			case tk.Refused:
				tl.Refused++
			}
			perUser[u.name] = tl
			report = append(report, o)
			if why := knownGap(o, q, dims[u.name], m); why != "" {
				known[why]++
				continue
			}
			if why := shownWithoutProgram(direct, o, q, hb); why != "" {
				known[why]++
				continue
			}
			if why := acrossPrograms(direct, o, q, cb, hb, truth, m); why != "" {
				known[why]++
				continue
			}
			if why := createdTies(direct, o, q, cb, hb); why != "" {
				known[why]++
				continue
			}
			if o.Verdict == tk.Leak || o.Verdict == tk.Missing || o.Verdict == tk.Differs || o.Verdict == tk.Lenient {
				bad = append(bad, o)
			}
		}
	}
	t.Logf("%d users x %d queries: %v", len(users), len(queries), counts)
	gaps := map[string]int{}
	for _, o := range report {
		if o.Verdict == tk.Refused && len(o.Objects) > 0 {
			gaps[o.Detail]++
		}
	}
	for why, n := range known {
		t.Logf("known gap (%d answers): %s", n, why)
	}
	for why, n := range gaps {
		t.Logf("coverage gap: %d answers refused while central shows facility data: %q", n, why)
	}
	if p := os.Getenv("HUB_REPORT"); p != "" {
		b, _ := json.MarshalIndent(report, "", "  ")
		os.WriteFile(p, b, 0o644)
	}
	checkBaseline(t, m, perUser)
	sort.SliceStable(bad, func(i, j int) bool { return rank(bad[i].Verdict) < rank(bad[j].Verdict) })
	for i, o := range bad {
		if i == 40 {
			t.Errorf("... and %d more", len(bad)-40)
			break
		}
		t.Errorf("%s %s %s (central %d, hub %d) %v %s", o.Verdict, o.User, o.Path, o.Central, o.Hub,
			short(o.Objects), o.Detail)
	}
}

// namesHiddenOwners reports whether this DHIS2 names, in programOwners, programs the
// reader may not read: DHIS2-22370, fixed in 2.41.12, 2.42.8 and 2.43.3. The hub never
// does (review O-02), so there the oracle holds it to what a fixed central answers.
func namesHiddenOwners(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 3 {
		return false
	}
	patch, err := strconv.Atoi(parts[2])
	fixed := map[int]int{41: 12, 42: 8, 43: 3}[compat.ParseMajor(version)]
	return err == nil && patch < fixed
}

func readablePrograms(t *testing.T, direct *tk.Central) map[string]bool {
	t.Helper()
	st, b, err := direct.Do("GET", "/api/programs?paging=false&fields=id,access%5Bdata%5Bread%5D%5D", nil)
	var res struct {
		Programs []struct {
			ID     string
			Access struct{ Data struct{ Read bool } }
		}
	}
	if err != nil || st != 200 || json.Unmarshal(b, &res) != nil {
		t.Fatalf("programs the user may read: %d %v", st, err)
	}
	out := map[string]bool{}
	for _, p := range res.Programs {
		out[p.ID] = p.Access.Data.Read
	}
	return out
}

// onlyOwnersIn drops the owners of other programs from an answer with one tracked
// entity or a list of them. Any other answer comes back as it is.
func onlyOwnersIn(readable map[string]bool, body []byte) []byte {
	var top map[string]any
	if json.Unmarshal(body, &top) != nil {
		return body
	}
	list, _ := top["trackedEntities"].([]any)
	for _, te := range append(slices.Clone(list), top) {
		te, _ := te.(map[string]any)
		if owners, ok := te["programOwners"].([]any); ok {
			te["programOwners"] = slices.DeleteFunc(owners, func(o any) bool {
				po, _ := o.(map[string]any)
				p, _ := po["program"].(string)
				return !readable[p]
			})
		}
	}
	b, err := json.Marshal(top)
	if err != nil {
		return body
	}
	return b
}

func TestOwnersOfAnUnfixedCentral(t *testing.T) {
	for v, want := range map[string]bool{"2.42.7.1": true, "2.42.8": false, "2.43.2.1": true, "2.43.3": false, "2.41.12": false, "2.44.0": false} {
		if got := namesHiddenOwners(v); got != want {
			t.Errorf("%s: %v", v, got)
		}
	}
	const in = `{"trackedEntities":[{"programOwners":[{"program":"Mch"},{"program":"Hiv"}],"trackedEntity":"A"}]}`
	const want = `{"trackedEntities":[{"programOwners":[{"program":"Mch"}],"trackedEntity":"A"}]}`
	if got := string(onlyOwnersIn(map[string]bool{"Mch": true, "Hiv": false}, []byte(in))); got != want {
		t.Errorf("got %s", got)
	}
}

// tally is one user's matches and refusals in a run of the oracle.
type tally struct {
	Match   int `json:"match"`
	Refused int `json:"refused"`
}

// checkBaseline holds the oracle to a floor (review section 10): the verdicts above
// fail on a wrong answer, but a hub that refused everything would pass them. Per user,
// the matches may not drop below, and the refusals may not rise above, the baseline
// checked in for the profile and DHIS2 version, taken from `hubtest run` on a fresh
// instance (docs/TESTING.md). HUB_ORACLE_BASELINE=write rewrites it from this run;
// review the diff before committing it.
func checkBaseline(t *testing.T, m *tk.Manifest, got map[string]tally) {
	t.Helper()
	path := filepath.Join("testdata", "oracle", fmt.Sprintf("%s-2.%d.json", m.Profile, compat.ParseMajor(m.DHIS2Version)))
	if os.Getenv("HUB_ORACLE_BASELINE") == "write" {
		b, _ := json.MarshalIndent(got, "", "  ")
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote the oracle baseline %s", path)
		return
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		t.Logf("no oracle baseline %s: matches and refusals are not held to one (HUB_ORACLE_BASELINE=write makes it)", path)
		return
	}
	var want map[string]tally
	if err == nil {
		err = json.Unmarshal(b, &want)
	}
	if err != nil {
		t.Fatalf("oracle baseline %s: %v", path, err)
	}
	for _, user := range slices.Sorted(maps.Keys(want)) {
		w, g := want[user], got[user]
		if _, ok := got[user]; !ok {
			t.Errorf("baseline %s: user %s was not asked", path, user)
			continue
		}
		if g.Match < w.Match {
			t.Errorf("baseline %s: %s has %d matches, the baseline %d", path, user, g.Match, w.Match)
		}
		if g.Refused > w.Refused {
			t.Errorf("baseline %s: %s has %d refusals, the baseline %d", path, user, g.Refused, w.Refused)
		}
		if g.Match > w.Match || g.Refused < w.Refused {
			t.Logf("baseline %s: %s did better (%d matches, %d refusals; baseline %d, %d): rewrite it", path, user,
				g.Match, g.Refused, w.Match, w.Refused)
		}
	}
	for user := range got {
		if _, ok := want[user]; !ok {
			t.Errorf("baseline %s: no entry for user %s; rewrite it", path, user)
		}
	}
}

// onlySamples finds a value of each program-only attribute (Program.OnlyAttrs) at the
// facility, keyed "only:<attribute>", for the generator's filters across programs.
func onlySamples(t *testing.T, e *tk.Env) map[string]string {
	out := map[string]string{}
	for _, p := range e.M.Programs {
		for _, a := range p.OnlyAttrs {
			var res struct {
				TEs []struct {
					Attributes []struct{ Attribute, Value string } `json:"attributes"`
				} `json:"trackedEntities"`
			}
			q := url.Values{"program": {p.ID}, "orgUnits": {e.M.Facility.ID}, "filter": {a + ":!null"},
				"order": {"createdAt:asc"}, "pageSize": {"1"}, "fields": {"attributes[attribute,value]"}}
			if err := e.Central.JSON("GET", "/api/tracker/trackedEntities?"+q.Encode(), nil, &res); err != nil {
				t.Fatalf("a value of %s: %v", a, err)
			}
			for _, te := range res.TEs {
				for _, x := range te.Attributes {
					if x.Attribute == a {
						out["only:"+a] = x.Value
					}
				}
			}
		}
	}
	return out
}

// seedOrderTies writes the ties the oracle's sequence comparison judges: five events of
// each event program sharing a scheduledAt, and four persons of the primary program
// sharing the search attribute's value, each in its own request a second apart so
// central's created times differ and the tie is broken by creation time, not UID. One
// client writes them all, before the sync that pulls them into the hub.
func seedOrderTies(t *testing.T, e *tk.Env, m *tk.Manifest, writer *tk.Client) {
	t.Helper()
	if writer == nil {
		return
	}
	today := time.Now().UTC().Format("2006-01-02")
	write := func(payload map[string]any) {
		t.Helper()
		if st, b := writer.Do("POST", tk.SyncImport, payload); st != 200 {
			t.Fatalf("seeding a tie: %d %.300s", st, b)
		}
		time.Sleep(time.Second) // created a second apart, so creation time breaks the tie
	}
	for _, p := range m.EventPrograms {
		if len(p.AOCs) > 0 {
			continue // its events need a category option the writer may not have access to
		}
		for i := 0; i < 5; i++ {
			_, payload := m.NewEvent(p, p.Stages[0], "")
			ev := payload["events"].([]any)[0].(map[string]any)
			delete(ev, "enrollment") // an event program's events have none
			ev["scheduledAt"] = today
			write(payload)
		}
	}
	if p := m.Primary(); p.SearchAttr != "" {
		for i := 0; i < 4; i++ {
			pr := m.NewPerson(p, "TieName")
			writer.Complete(p, pr)
			write(pr.Payload)
		}
	}
}

// shownWithoutProgram accepts one leak by design (decided 2026-10-28): a person opened
// with a program central does not show them in for this user (owned elsewhere), whom
// the hub answers with no enrollment or owner in that program, and only attributes,
// enrollments' programs and owners' programs central gives the same user without the
// program. A program central hides stays a leak (review O-02), and so does any leak where
// central shows the person with the program. The hub cannot tell "enrolled
// elsewhere" from "not enrolled" for a person it holds without that enrollment, and
// refusing would stop enrolling a known person offline. Central is asked once more,
// without the program, only for such an answer.
func shownWithoutProgram(direct *tk.Central, o tk.Outcome, q tk.Query, hubBody []byte) string {
	if o.Verdict != tk.Leak || o.Central == 200 || !q.Single || q.Kind != "trackedEntities" || strings.HasPrefix(q.Program, "tet:") {
		return ""
	}
	var hub struct {
		Attributes    []struct{ Attribute, Value string }
		Enrollments   []struct{ Program string }
		ProgramOwners []struct{ Program string }
	}
	if json.Unmarshal(hubBody, &hub) != nil {
		return ""
	}
	for _, e := range hub.Enrollments {
		if e.Program == q.Program {
			return ""
		}
	}
	for _, po := range hub.ProgramOwners {
		if po.Program == q.Program {
			return ""
		}
	}
	u, err := url.Parse(q.Path)
	if err != nil {
		return ""
	}
	v := u.Query()
	v.Del("program")
	u.RawQuery = v.Encode()
	st, b, err := direct.Do("GET", u.String(), nil)
	if err != nil || st != 200 {
		return ""
	}
	var central struct {
		Attributes []struct{ Attribute, Value string }
	}
	if json.Unmarshal(b, &central) != nil {
		return ""
	}
	var hubTE, centralTE map[string]any
	if json.Unmarshal(hubBody, &hubTE) != nil || json.Unmarshal(b, &centralTE) != nil {
		return ""
	}
	for _, list := range []string{"enrollments", "programOwners"} {
		if len(tk.HiddenPrograms(list, hubTE, centralTE)) > 0 {
			return ""
		}
	}
	shown := map[string]string{}
	for _, a := range central.Attributes {
		shown[a.Attribute] = a.Value
	}
	for _, a := range hub.Attributes {
		if v, ok := shown[a.Attribute]; !ok || v != a.Value {
			return ""
		}
	}
	return "a person owned elsewhere opened with that program: the hub shows what central shows without the program, no enrollment (decided 2026-10-28)"
}

// The excuse for a person owned elsewhere covers what central shows without the program
// and nothing more: a program central hides, in the owners or the enrollments, stays a
// leak (review O-02), and so does any leak where central shows the person with the program.
func TestShownWithoutProgramExcusesNoHiddenProgram(t *testing.T) {
	const attrs = `"trackedEntity":"A","attributes":[{"attribute":"Name","value":"x"}]`
	const mch, hiv, tb = `{"program":"Mch","orgUnit":"G"}`, `{"program":"Hiv","orgUnit":"F"}`, `{"program":"Tb","orgUnit":"F"}`
	answer := func(enrollments, owners string) string {
		return fmt.Sprintf(`{%s,"enrollments":[%s],"programOwners":[%s]}`, attrs, enrollments, owners)
	}
	q := tk.Query{Kind: "trackedEntities", Program: "Mch", Single: true, Path: "/api/tracker/trackedEntities/A?program=Mch"}
	truth := &tk.Truth{Owned: map[string]map[string]bool{"Mch": {}, "Hiv": {"A": true}, "Tb": {"A": true}}}
	for _, c := range []struct {
		name               string
		status             int    // central's, with the program
		with, without, hub string // central with and without the program, and the hub
		excused            bool
	}{
		{"nothing of any program", 404, `{}`, answer("", ""), answer("", ""), true},
		{"an owner central shows without the program", 404, `{}`, answer("", tb), answer("", tb), true},
		{"an owner central hides", 404, `{}`, answer("", tb), answer("", hiv), false},
		{"an enrollment central hides", 404, `{}`, answer(tb, tb), answer(hiv, ""), false},
		{"the program asked for", 404, `{}`, answer("", tb), answer("", mch), false},
		{"central shows the person, the hub names another program", 200, answer("", mch), answer("", tb), answer("", tb), false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("program") != "" {
				t.Errorf("%s: asked central with the program", c.name)
			}
			fmt.Fprint(w, c.without)
		}))
		o := tk.Judge(truth, q, "u", c.status, []byte(c.with), 200, []byte(c.hub))
		if o.Verdict != tk.Leak {
			t.Errorf("%s: %s, want LEAK", c.name, o.Verdict)
		}
		if why := shownWithoutProgram(tk.NewCentral(srv.URL, "u", "p"), o, q, []byte(c.hub)); (why != "") != c.excused {
			t.Errorf("%s: excused %q, want excused %v", c.name, why, c.excused)
		}
		srv.Close()
	}
}

// acrossPrograms accepts two differences on lists filtered (events, filterAttributes)
// or ordered (persons, order) on an attribute of another program only (review R-03),
// each checked object by object:
//
//   - The user cannot read that program. Central still matches and orders on its values
//     (seen on 2.42 and 2.43, 11 November 2026); the hub does not, as if the values were
//     empty, so that a user learns nothing of a program they cannot read (R-03). For an
//     order, the hub's sequence must then be central's newest first, its order for
//     empty values: an order by the real values would be the disclosure.
//   - The user reads that program, but the facility does not own the person in it. The
//     hub holds a program's attributes of a person only from pulling the person for that
//     program, and pulls only what the facility owns; central matches the values it
//     holds. For an order, the persons the facility owns in that program must be in
//     central's sequence.
func acrossPrograms(direct *tk.Central, o tk.Outcome, q tk.Query, centralBody, hubBody []byte, truth *tk.Truth, m *tk.Manifest) string {
	u, err := url.Parse(q.Path)
	if err != nil {
		return ""
	}
	v := u.Query()
	param := "filterAttributes"
	if o.Verdict == tk.Differs && strings.Contains(o.Detail, "order differs") && q.Kind == "trackedEntities" {
		param = "order"
	} else if o.Verdict != tk.Missing || q.Kind != "events" {
		return ""
	}
	attr, _, _ := strings.Cut(v.Get(param), ":")
	other := ""
	for _, p := range m.Programs {
		if p.ID != q.Program && slices.Contains(p.OnlyAttrs, attr) {
			other = p.ID
		}
	}
	if other == "" {
		return ""
	}
	var acc struct {
		Access struct {
			Data struct{ Read bool } `json:"data"`
		} `json:"access"`
	}
	st, b, err := direct.Do("GET", "/api/programs/"+other+"?fields=access", nil)
	if err != nil {
		return ""
	}
	reads := st == 200 && json.Unmarshal(b, &acc) == nil && acc.Access.Data.Read
	const noRead = "a list filtered or ordered on an attribute of a program the user cannot read: central matches and orders on its values, the hub as if empty (review R-03; central seen 11 November 2026)"
	const notHeld = "a list filtered or ordered on an attribute of another program, for persons the facility does not own in that program: central uses the values it holds, the hub never pulled them"
	type row struct{ TrackedEntity, Event string }
	seq := func(b []byte) []row {
		var l struct{ TrackedEntities, Events, Instances []row }
		json.Unmarshal(b, &l)
		return append(append(l.TrackedEntities, l.Events...), l.Instances...)
	}
	if param == "filterAttributes" {
		if !reads {
			return noRead
		}
		te := map[string]string{}
		for _, r := range seq(centralBody) {
			te[r.Event] = r.TrackedEntity
		}
		for _, ev := range o.Objects {
			if te[ev] == "" || truth.Owned[other][te[ev]] {
				return ""
			}
		}
		return notHeld
	}
	ids := func(rs []row) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.TrackedEntity)
		}
		return out
	}
	hub := ids(seq(hubBody))
	if !reads {
		v.Set("order", "createdAt:desc")
		u.RawQuery = v.Encode()
		st, b, err := direct.Do("GET", u.String(), nil)
		if err != nil || st != 200 {
			return ""
		}
		var newest []string
		for _, id := range ids(seq(b)) {
			if slices.Contains(hub, id) {
				newest = append(newest, id)
			}
		}
		if !slices.Equal(hub, newest) {
			return ""
		}
		return noRead
	}
	held := func(l []string) []string {
		return slices.DeleteFunc(slices.Clone(l), func(id string) bool { return !truth.Owned[other][id] })
	}
	var central []string
	for _, id := range ids(seq(centralBody)) {
		if slices.Contains(hub, id) {
			central = append(central, id)
		}
	}
	if !slices.Equal(held(hub), held(central)) {
		return ""
	}
	return notHeld
}

// createdTies accepts a list ordered by createdAt whose order differs from central's
// only among records created in the same millisecond: central breaks those ties in the
// order's direction, the hub by UID descending (seen on 2.43, where the seed import
// creates several people and events in one millisecond; decided 2026-11-03 to
// accept, as such ties come from imports).
func createdTies(direct *tk.Central, o tk.Outcome, q tk.Query, centralBody, hubBody []byte) string {
	if o.Verdict != tk.Differs || !strings.Contains(o.Detail, "order differs") || orderField(q) != "createdAt" ||
		(q.Kind != "trackedEntities" && q.Kind != "events") {
		return ""
	}
	type row struct{ TrackedEntity, Event, CreatedAt string }
	rows := func(b []byte) []row {
		var l struct{ TrackedEntities, Events []row }
		json.Unmarshal(b, &l)
		return append(l.TrackedEntities, l.Events...)
	}
	ids := func(b []byte) []string {
		var out []string
		for _, r := range rows(b) {
			out = append(out, r.TrackedEntity+r.Event)
		}
		return out
	}
	hub, central := ids(hubBody), ids(centralBody)
	if len(hub) == 0 || len(hub) != len(central) {
		return ""
	}
	// Every record's creation time, from the whole list: a first page of the hub's
	// may hold records central puts on its second.
	u, err := url.Parse(q.Path)
	if err != nil {
		return ""
	}
	v := u.Query()
	v.Set("fields", "trackedEntity,event,createdAt")
	v.Set("paging", "false")
	v.Del("page")
	v.Del("pageSize")
	u.RawQuery = v.Encode()
	st, b, err := direct.Do("GET", u.String(), nil)
	if err != nil || st != 200 {
		return ""
	}
	created := map[string]string{}
	for _, r := range rows(b) {
		created[r.TrackedEntity+r.Event] = r.CreatedAt
	}
	desc := strings.HasSuffix(strings.Split(v.Get("order"), ",")[0], ":desc")
	times := func(l []string) []string {
		var out []string
		for i, id := range l {
			t := created[id]
			if t == "" || (i > 0 && ((!desc && out[i-1] > t) || (desc && out[i-1] < t))) {
				return nil
			}
			out = append(out, t)
		}
		return out
	}
	// Both sorted by creation time, with the same times in the same places: they
	// differ only in the order of records created in the same millisecond.
	ht, ct := times(hub), times(central)
	if ht == nil || !slices.Equal(ht, ct) {
		return ""
	}
	return "a list ordered by createdAt with records created in the same millisecond: central breaks the ties in the order's direction, the hub by UID descending (2.43's seed import; decided 2026-11-03)"
}

// knownGap names a difference the hub accepts by design or has not closed yet, so
// it is reported but does not fail the run. Everything else does.
func knownGap(o tk.Outcome, q tk.Query, dims map[string]string, m *tk.Manifest) string {
	enrollmentCombo := false
	for _, p := range m.Programs {
		enrollmentCombo = enrollmentCombo || (p.ID == q.Program && p.EnrollmentCombo)
	}
	switch {
	case o.Verdict == tk.Missing && enrollmentCombo:
		return "a program with an enrollment category combination (2.43): central lists a person whose enrollment the user may not see without it, and shows the enrollment's events the user may see; the hub pulls people with their enrollments and holds neither"
	case o.Verdict == tk.Lenient && strings.Contains(o.Detail, "attributes should be mentioned in the search criteria"):
		return "an ACCESSIBLE search with fewer attributes than the program requires: central refuses it (409), the hub answers from facility data"
	case o.Verdict == tk.Missing && q.Kind == "events" && dims["tet"] == "none":
		return "events for a user without tracked entity type access: central shows them, the hub pulls by tracked entity"
	case o.Verdict == tk.Differs && q.Single && q.Kind == "events" && strings.HasPrefix(m.DHIS2Version, "2.42") &&
		onlyMoreDataValues(o.Detail):
		return "2.42's single-event endpoint leaves out data values its event lists show the same user (Laos); the hub answers as the lists"
	case o.Verdict == tk.Differs && strings.Contains(o.Detail, "order differs") && orderField(q) == searchAttr(m, q):
		return "an order on the program's search attribute: central collates text in the database's locale (Aïcha sorts as Aicha), the hub compares bytes; ties on the same value break by creation time, newest first, as central does (measured 2026-11-02)"
	case o.Verdict == tk.Lenient && orderField(q) == "scheduledAt" && strings.Contains(o.Detail, "Cannot order by 'scheduledDate'"):
		return "an event program's events ordered by scheduledAt: 2.43 refuses the order (400), the hub answers it as 2.42 does (seen 2026-11-03)"
	}
	return ""
}

// orderField is the first field of the request's order parameter ("" when none).
func orderField(q tk.Query) string {
	u, err := url.Parse(q.Path)
	if err != nil {
		return ""
	}
	f, _, _ := strings.Cut(strings.Split(u.Query().Get("order"), ",")[0], ":")
	return f
}

// searchAttr is the search attribute of the query's program, if it has one.
func searchAttr(m *tk.Manifest, q tk.Query) string {
	for _, p := range m.Programs {
		if p.ID == q.Program {
			return p.SearchAttr
		}
	}
	return ""
}

// onlyMoreDataValues reports whether a DIFFERS detail ("hub: {...}\ncentral: {...}")
// differs only by data values the hub shows and central's answer leaves out.
func onlyMoreDataValues(detail string) bool {
	hubPart, centralPart, ok := strings.Cut(strings.TrimPrefix(detail, "hub: "), "\ncentral: ")
	if !ok {
		return false
	}
	var hub, central map[string]any
	if json.Unmarshal([]byte(hubPart), &hub) != nil || json.Unmarshal([]byte(centralPart), &central) != nil {
		return false
	}
	hv, _ := hub["dataValues"].([]any)
	cv, _ := central["dataValues"].([]any)
	for _, v := range cv {
		if !slices.Contains(hv, v) {
			return false
		}
	}
	delete(hub, "dataValues")
	delete(central, "dataValues")
	a, _ := json.Marshal(hub)
	b, _ := json.Marshal(central)
	return string(a) == string(b) && len(hv) > len(cv)
}

func rank(v string) int { return strings.Index(tk.Leak+tk.Missing+tk.Differs, v) }

func short(s []string) []string {
	if len(s) > 5 {
		return append(s[:5:5], fmt.Sprintf("+%d", len(s)-5))
	}
	return s
}

// cuts picks watermarks for the incremental queries from central's update times of a
// program's people (kind trackedEntities) or events at the facility: one before them
// all, the median, and the newest, so central answers all, about half, and next to
// nothing, and the hub's answer must hold each.
func cuts(t *testing.T, e *tk.Env, kind, program string) []string {
	v := url.Values{"program": {program}, "paging": {"false"}}
	if kind == "events" {
		v.Set("orgUnit", e.M.Facility.ID)
		v.Set("fields", "event,updatedAt")
	} else {
		v.Set("orgUnits", e.M.Facility.ID)
		v.Set("fields", "trackedEntity,updatedAt")
	}
	var res map[string][]struct {
		UpdatedAt string `json:"updatedAt"`
	}
	if err := e.Central.JSON("GET", "/api/tracker/"+kind+"?"+v.Encode(), nil, &res); err != nil {
		t.Fatalf("cuts for %s: %v", program, err)
	}
	var times []string
	for _, x := range append(res[kind], res["instances"]...) {
		if x.UpdatedAt != "" {
			times = append(times, x.UpdatedAt)
		}
	}
	return watermarks(times)
}

// watermarks are the three cuts for a list's update times (one when it has none): a
// time before them all, the median, and the newest. A median on the newest time
// (records imported in the same millisecond) becomes the millisecond before it, so
// the number of queries never depends on how the seed's times fell (TestWatermarksAreAlwaysThree).
func watermarks(times []string) []string {
	out := []string{"2000-01-01T00:00:00.000"}
	if len(times) == 0 {
		return out
	}
	times = slices.Sorted(slices.Values(times))
	median, newest := times[len(times)/2], times[len(times)-1]
	if median == newest {
		const layout = "2006-01-02T15:04:05.000"
		if t, err := time.Parse(layout, newest); err == nil {
			median = t.Add(-time.Millisecond).Format(layout)
		}
	}
	return append(out, median, newest)
}

// samples picks values from the data for the query generator: a search attribute
// value and a unique value of an owned tracked entity, the entity itself, and one
// the facility does not own.
func samples(t *testing.T, e *tk.Env, p tk.Program, truth *tk.Truth) map[string]string {
	out := map[string]string{}
	var owned []string
	for uid := range truth.Owned[p.ID] {
		owned = append(owned, uid)
	}
	sort.Strings(owned)
	for _, uid := range owned {
		var te struct {
			Attributes []struct{ Attribute, Value string } `json:"attributes"`
		}
		if err := e.Central.JSON("GET", "/api/tracker/trackedEntities/"+uid+"?program="+p.ID+"&fields=attributes", nil, &te); err != nil {
			continue
		}
		for _, a := range te.Attributes {
			if a.Attribute == p.SearchAttr && out["search"] == "" {
				out["search"], out["owned"] = a.Value, uid
			}
			if a.Attribute == p.UniqueAttr && out["unique"] == "" {
				out["unique"] = a.Value
			}
		}
		if out["search"] != "" && (p.UniqueAttr == "" || out["unique"] != "") {
			break
		}
	}
	var res struct {
		TEs []struct {
			TrackedEntity string `json:"trackedEntity"`
		} `json:"trackedEntities"`
	}
	q := url.Values{"program": {p.ID}, "orgUnits": {e.M.Sibling.ID}, "pageSize": {"1"}, "fields": {"trackedEntity"}}
	if e.Central.JSON("GET", "/api/tracker/trackedEntities?"+q.Encode(), nil, &res) == nil && len(res.TEs) > 0 {
		out["foreign"] = res.TEs[0].TrackedEntity
	}
	return out
}

func TestOnlyMoreDataValues(t *testing.T) {
	more := "hub: {\"event\":\"E\",\"dataValues\":[\"a\",\"b\"]}\ncentral: {\"event\":\"E\",\"dataValues\":[\"a\"]}"
	other := "hub: {\"event\":\"E\",\"status\":\"ACTIVE\",\"dataValues\":[\"a\",\"b\"]}\ncentral: {\"event\":\"E\",\"status\":\"COMPLETED\",\"dataValues\":[\"a\"]}"
	fewer := "hub: {\"event\":\"E\",\"dataValues\":[\"a\"]}\ncentral: {\"event\":\"E\",\"dataValues\":[\"a\",\"b\"]}"
	if !onlyMoreDataValues(more) || onlyMoreDataValues(other) || onlyMoreDataValues(fewer) {
		t.Fatal("onlyMoreDataValues")
	}
}
