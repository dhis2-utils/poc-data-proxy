// Package adversarial runs the worst cases of docs/ADVERSARIAL-TESTING.md against the
// real DHIS2 in HUB_MANIFEST: clients keep saving through a hub while its network,
// its process or central fail, and every save the hub confirmed is then looked up on
// central.
package adversarial

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tk "github.com/dhis2/facility-hub/internal/testkit"
)

// netSave is one save a client attempted: a registration (person, enrollment and one
// event) or an update of that event's value.
type netSave struct {
	User      string
	TE, Enr   string
	Event     string
	Value     string // the event's value of netDE after this save
	Update    bool
	Confirmed bool // the hub answered with a report of everything stored
	Online    bool // central answered (the hub's own answers carry X-Hub-Mode)
	At        time.Time
	Dur       time.Duration // how long the client waited
	Status    int
	Err       string
}

// netLedger records every save of a scenario.
type netLedger struct {
	mu    sync.Mutex
	saves []netSave
}

func (l *netLedger) add(s netSave) {
	l.mu.Lock()
	l.saves = append(l.saves, s)
	l.mu.Unlock()
}

func (l *netLedger) all() []netSave {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]netSave(nil), l.saves...)
}

func (l *netLedger) summary() string {
	var conf, unconf, online, upd int
	for _, s := range l.all() {
		if s.Confirmed {
			conf++
			if s.Online {
				online++
			}
		} else {
			unconf++
		}
		if s.Update {
			upd++
		}
	}
	why := map[string]int{}
	for _, s := range l.all() {
		if !s.Confirmed {
			k := s.Err
			if k == "" {
				k = strconv.Itoa(s.Status)
			}
			why[k[:min(len(k), 160)]]++
		}
	}
	return fmt.Sprintf("%d saves: %d confirmed (%d by central, %d by the hub), %d not confirmed; %d of them updates; not confirmed: %v",
		conf+unconf, conf, online, conf-online, unconf, upd, why)
}

// netRun is one scenario: a hub process, its uplink and the clients saving through it.
type netRun struct {
	t      *testing.T
	e      *tk.Env
	p      *tk.Proc
	prog   tk.Program
	stage  string
	de     string // the data element each save sets
	tag    string // in every person's name, to find them on central
	ledger *netLedger
	// pace is the writers' pause between saves (write sets it; waitDrained slows it).
	pace atomic.Int64
}

// drainPause is each writer's pause while the outbox drains: the three writers then
// save about once a second together, above a busy facility's peak. During a fault they
// write as fast as write's pause says, to build a large backlog; holding that rate
// through the drain measured the host's speed instead (about 10 saves a second, as
// fast as the hub pushes against central on 2.42; 17 November 2026).
const drainPause = 3 * time.Second

// waitDrained waits for the outbox to drain with the writers at drainPause, and
// restores their pace after.
func (r *netRun) waitDrained(what string, limit time.Duration) {
	r.t.Helper()
	was := r.pace.Swap(int64(drainPause))
	defer r.pace.Store(was)
	r.p.WaitFor(what, limit, tk.Drained)
}

// netStart sets a hub up for the facility in HUB_MANIFEST, logs the writers in once
// (so each has a key slot and can unlock the hub after a restart), and moves the hub
// to its own process.
func netStart(t *testing.T) *netRun {
	t.Helper()
	r := netPrepare(t)
	r.begin()
	return r
}

// begin is netStart for a run prepared by netPrepare (whose Env a scenario may change
// first, such as central's address).
func (r *netRun) begin() {
	t := r.t
	t.Helper()
	e := r.e
	e.Setup()
	for _, role := range []string{tk.RoleNurse, tk.RoleRestricted} {
		if _, ok := e.M.User(role); ok {
			e.Web(role).Login()
		}
	}
	e.Sync()
	r.p = e.Detach()
	t.Cleanup(r.keepLog)
	r.p.WaitFor("online", time.Minute, tk.Online)
	t.Logf("run tag %s; hub log %s", r.tag, r.p.Log)
}

// netPrepare picks what the writers save, for a hub not yet set up.
func netPrepare(t *testing.T) *netRun {
	t.Helper()
	e := tk.Start(t)
	if !e.Live() {
		t.Skip("adversarial scenarios run against a real DHIS2 (HUB_MANIFEST)")
	}
	return newRun(t, e)
}

// newRun is a run's clients and ledger for the Env's primary program, writing in a
// stage every writer may use, with a numeric value to change.
func newRun(t *testing.T, e *tk.Env) *netRun {
	r := &netRun{t: t, e: e, prog: e.M.Primary(), tag: "Zqadv" + strings.ToLower(tk.UID()[:6]), ledger: &netLedger{}}
	for _, st := range r.prog.Stages {
		if st == r.prog.RestrictedStage {
			continue
		}
		for de, v := range r.prog.EventValues[st] {
			if _, err := strconv.Atoi(v); err == nil {
				r.stage, r.de = st, de
			}
		}
		if r.de != "" {
			break
		}
	}
	if r.de == "" {
		r.stage, r.de = numericElement(t, e, r.prog)
	}
	if r.de == "" {
		t.Skip("the primary program has no stage with a numeric value to save")
	}
	return r
}

// numericElement is an optional number data element of one of p's stages on central,
// for a program whose required event values hold no number (Sierra Leone's); "" when
// there is none.
func numericElement(t *testing.T, e *tk.Env, p tk.Program) (stage, de string) {
	t.Helper()
	if !e.Live() {
		return "", ""
	}
	for _, st := range p.Stages {
		if st == p.RestrictedStage {
			continue
		}
		var res struct {
			PSDEs []struct {
				Compulsory  bool
				DataElement struct {
					ID, ValueType string
					OptionSet     *struct{ ID string }
				}
			} `json:"programStageDataElements"`
		}
		if err := e.Central.JSON("GET", "/api/programStages/"+st+
			"?fields=programStageDataElements[compulsory,dataElement[id,valueType,optionSet[id]]]", nil, &res); err != nil {
			t.Fatal(err)
		}
		for _, x := range res.PSDEs {
			d := x.DataElement
			if !x.Compulsory && d.OptionSet == nil && slices.Contains([]string{"NUMBER", "INTEGER", "INTEGER_POSITIVE",
				"INTEGER_ZERO_OR_POSITIVE"}, d.ValueType) {
				return st, d.ID
			}
		}
	}
	return "", ""
}

// netWriter is one client saving in a loop: new registrations, and updates of the
// value of events it registered before.
type netWriter struct {
	r    *netRun
	c    *tk.Client
	web  bool
	mine []netSave
}

func (r *netRun) writers() []*netWriter {
	var ws []*netWriter
	for _, role := range []string{tk.RoleNurse, tk.RoleRestricted} {
		if _, ok := r.e.M.User(role); !ok {
			continue
		}
		w := &netWriter{r: r, c: r.e.Web(role), web: true}
		w.c.Try("POST", "/api/auth/login", map[string]string{"username": w.c.User, "password": r.e.M.Password})
		ws = append(ws, w)
	}
	ws = append(ws, &netWriter{r: r, c: r.e.Android(tk.RoleNurse)})
	return ws
}

// write starts the writers; the returned function stops them and waits.
func (r *netRun) write(pause time.Duration) (stop func()) {
	r.pace.Store(int64(pause))
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, w := range r.writers() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				w.once()
				time.Sleep(time.Duration(r.pace.Load()))
			}
		}()
	}
	var once sync.Once
	return func() { once.Do(func() { close(done); wg.Wait() }) }
}

// once makes one save: every third an update of an earlier confirmed event.
func (w *netWriter) once() {
	r := w.r
	s := netSave{User: w.c.User, Value: strconv.Itoa(30 + rand.N(60)), At: time.Now()}
	var payload map[string]any
	if len(w.mine) > 0 && rand.N(3) == 0 {
		prev := w.mine[rand.N(len(w.mine))]
		s.TE, s.Enr, s.Event, s.Update = prev.TE, prev.Enr, prev.Event, true
		payload = map[string]any{"events": []any{r.event(s)}}
	} else {
		pr := r.e.M.NewPerson(r.prog, r.tag+strings.ToLower(tk.UID()[:5]))
		s.TE, s.Enr, s.Event = pr.TE, pr.Enrollment, tk.UID()
		// Generated values the program requires (Sierra Leone's case ID), reserved
		// through the hub as the apps do; a reservation that fails is the save's failure.
		for _, attr := range r.prog.MandatoryGenerated {
			st, _, b, err := w.c.Try("GET", "/api/trackedEntityAttributes/"+attr+"/generate", nil)
			var v struct{ Value string }
			if json.Unmarshal(b, &v); err != nil || st != 200 || v.Value == "" {
				s.Status, s.Dur, s.Err = st, time.Since(s.At), fmt.Sprintf("reserving %s: %d %v %.200s", attr, st, err, b)
				r.ledger.add(s)
				return
			}
			pr.SetAttr(attr, v.Value)
		}
		te := pr.Payload["trackedEntities"].([]any)[0].(map[string]any)
		te["enrollments"].([]any)[0].(map[string]any)["events"] = []any{r.event(s)}
		payload = pr.Payload
	}
	st, hdr, b, err := w.post(payload)
	s.Status, s.Dur = st, time.Since(s.At)
	if err != nil {
		s.Err = err.Error()
	} else if (st == 401 || st == 302) && w.web {
		w.c.Try("POST", "/api/auth/login", map[string]string{"username": w.c.User, "password": r.e.M.Password})
	}
	s.Confirmed = err == nil && accepted(st, b)
	s.Online = hdr == ""
	if !s.Confirmed && err == nil && st != 401 && st != 302 {
		s.Err = fmt.Sprintf("%d %.300s", st, b)
	}
	r.ledger.add(s)
	if s.Confirmed && !s.Update {
		w.mine = append(w.mine, s)
	}
}

// register saves until the writer has registered n people, or as many as the hub has
// reserved values for: offline it gets no more, so waiting for them would never end.
// Any other registration that fails ends the test.
func (w *netWriter) register(n int) {
	w.r.t.Helper()
	for len(w.mine) < n {
		w.once()
		all := w.r.ledger.all()
		switch last := all[len(all)-1]; {
		case last.Confirmed || last.Update:
		case poolEmpty(last):
			w.r.t.Logf("%d of %d people registered: %s", len(w.mine), n, last.Err)
			return
		default:
			w.r.t.Fatalf("a registration was not confirmed: %d %s", last.Status, last.Err)
		}
	}
}

// poolEmpty reports whether a save failed because the hub has no reserved values left.
// Any other failed reservation (refused, no answer) is a fault, not an empty pool.
func poolEmpty(s netSave) bool {
	return s.Status == 503 && strings.HasPrefix(s.Err, "reserving ") && strings.Contains(s.Err, "no reserved values left")
}

func (w *netWriter) post(payload map[string]any) (int, string, []byte, error) {
	st, h, b, err := w.c.Try("POST", tk.SyncImport, payload)
	return st, h.Get("X-Hub-Mode"), b, err
}

func (r *netRun) event(s netSave) map[string]any {
	dvs := []any{map[string]any{"dataElement": r.de, "value": s.Value}}
	for de, v := range r.prog.EventValues[r.stage] {
		if de != r.de {
			dvs = append(dvs, map[string]any{"dataElement": de, "value": tk.DataValue(v, s.At.UTC().Format("2006-01-02"))})
		}
	}
	return map[string]any{"event": s.Event, "enrollment": s.Enr, "program": r.prog.ID, "programStage": r.stage,
		"orgUnit": r.e.M.Facility.ID, "occurredAt": s.At.UTC().Format("2006-01-02"), "status": "ACTIVE", "dataValues": dvs}
}

// accepted: the import report says everything was stored (cmd/hubload's rule).
func accepted(status int, body []byte) bool {
	if status != 200 {
		return false
	}
	var rep struct {
		Status string `json:"status"`
		Stats  struct {
			Ignored int `json:"ignored"`
		} `json:"stats"`
	}
	return json.Unmarshal(body, &rep) == nil && rep.Status == "OK" && rep.Stats.Ignored == 0
}

// netCheck is what central holds of the ledger's saves.
type netCheck struct {
	Lost       []string // confirmed, not on central (or different)
	Partial    []string // an unconfirmed registration stored in part
	Duplicates []string
	Wrong      []string // on central with another value or author
	Checked    int
}

func (c netCheck) ok() bool {
	return len(c.Lost)+len(c.Partial)+len(c.Duplicates)+len(c.Wrong) == 0
}

func (c netCheck) String() string {
	return fmt.Sprintf("%d registrations checked; lost %d %v; partial %d %v; duplicates %d %v; wrong %d %v",
		c.Checked, len(c.Lost), first(c.Lost), len(c.Partial), first(c.Partial), len(c.Duplicates), first(c.Duplicates),
		len(c.Wrong), first(c.Wrong))
}

func first(s []string) []string {
	if len(s) > 5 {
		return s[:5]
	}
	return s
}

// check reads every registration of the ledger from central as the superuser: each
// confirmed one is there whole, by its author, with the value of the last confirmed
// save (or of a later unconfirmed one, which may have landed); each unconfirmed one
// is there whole or not at all; nobody of this run is on central twice.
func (r *netRun) check() netCheck {
	r.t.Helper()
	var out netCheck
	byEvent := map[string][]netSave{}
	var order []string
	for _, s := range r.ledger.all() {
		if byEvent[s.Event] == nil {
			order = append(order, s.Event)
		}
		byEvent[s.Event] = append(byEvent[s.Event], s)
	}
	for _, ev := range order {
		saves := byEvent[ev]
		reg := saves[0] // the registration comes first
		if reg.Update {
			continue
		}
		out.Checked++
		te := r.central("trackedEntities", reg.TE, "trackedEntity,createdBy,deleted")
		enr := r.central("enrollments", reg.Enr, "enrollment,deleted")
		evo := r.central("events", reg.Event, "event,createdBy,dataValues,deleted")
		have := 0
		for _, o := range []map[string]any{te, enr, evo} {
			if o != nil && o["deleted"] != true {
				have++
			}
		}
		confirmed := false
		for _, s := range saves {
			confirmed = confirmed || (s.Confirmed && !s.Update)
		}
		switch {
		case confirmed && have < 3:
			out.Lost = append(out.Lost, fmt.Sprintf("%s by %s at %s (%d of 3 on central)", reg.TE, reg.User, reg.At.Format("15:04:05.000"), have))
			continue
		case !confirmed && have > 0 && have < 3:
			out.Partial = append(out.Partial, fmt.Sprintf("%s (%d of 3)", reg.TE, have))
			continue
		case have == 0:
			continue
		}
		if u := username(te, "createdBy"); u != reg.User {
			out.Wrong = append(out.Wrong, fmt.Sprintf("%s created by %q, saved by %s", reg.TE, u, reg.User))
		}
		got := value(evo, r.de)
		if want := possible(saves); !want[got] {
			var hist []string
			for _, s := range saves {
				hist = append(hist, fmt.Sprintf("%s %s confirmed=%v byCentral=%v %s", s.At.Format("15:04:05.000"), s.Value, s.Confirmed, s.Online, s.Err))
			}
			out.Wrong = append(out.Wrong, fmt.Sprintf("event %s: central %q, want one of %v; saves: %s", ev, got, keys(want), strings.Join(hist, "; ")))
		}
	}
	// Duplicates: central holds each person of this run once, and each enrollment one
	// event.
	q := url.Values{"program": {r.prog.ID}, "orgUnits": {r.e.M.Facility.ID}, "fields": {"trackedEntity,enrollments[enrollment,events[event]]"},
		"filter": {r.prog.SearchAttr + ":like:" + r.tag}, "paging": {"false"}}
	var res struct {
		TEs []struct {
			TE   string `json:"trackedEntity"`
			Enrs []struct {
				Enr    string `json:"enrollment"`
				Events []any  `json:"events"`
			} `json:"enrollments"`
		} `json:"trackedEntities"`
	}
	if err := r.e.Central.JSON("GET", "/api/tracker/trackedEntities?"+q.Encode(), nil, &res); err != nil {
		r.t.Fatalf("listing the run's people on central: %v", err)
	}
	seen := map[string]bool{}
	known := map[string]bool{}
	for _, s := range r.ledger.all() {
		known[s.TE] = true
	}
	for _, te := range res.TEs {
		if seen[te.TE] || !known[te.TE] {
			out.Duplicates = append(out.Duplicates, "person "+te.TE)
		}
		seen[te.TE] = true
		for _, en := range te.Enrs {
			if len(en.Events) > 1 {
				out.Duplicates = append(out.Duplicates, fmt.Sprintf("enrollment %s has %d events", en.Enr, len(en.Events)))
			}
		}
	}
	return out
}

// possible is the set of values central may hold for an event: the last confirmed
// save's, or any later unconfirmed one's.
func possible(saves []netSave) map[string]bool {
	last := -1
	for i, s := range saves {
		if s.Confirmed {
			last = i
		}
	}
	out := map[string]bool{}
	start := 0
	if last >= 0 {
		out[saves[last].Value] = true
		start = last + 1
	}
	for _, s := range saves[start:] {
		out[s.Value] = true
	}
	return out
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (r *netRun) central(kind, uid, fields string) map[string]any {
	st, b, err := r.e.Central.Do("GET", "/api/tracker/"+kind+"/"+uid+"?fields="+fields, nil)
	if err != nil {
		r.t.Fatalf("reading %s %s on central: %v", kind, uid, err)
	}
	if st != 200 {
		return nil
	}
	var o map[string]any
	json.Unmarshal(b, &o)
	return o
}

func username(o map[string]any, key string) string {
	m, _ := o[key].(map[string]any)
	s, _ := m["username"].(string)
	return s
}

func value(ev map[string]any, de string) string {
	dvs, _ := ev["dataValues"].([]any)
	for _, x := range dvs {
		if m, _ := x.(map[string]any); m["dataElement"] == de {
			s, _ := m["value"].(string)
			return s
		}
	}
	return ""
}

// finish waits for the hub to push everything by itself, checks central and reports.
func (r *netRun) finish(drain time.Duration) netCheck {
	r.t.Helper()
	start := time.Now()
	r.waitDrained("the outbox to drain", drain)
	r.t.Logf("drained %s after the fault ended", time.Since(start).Round(time.Second))
	r.t.Logf("ledger: %s", r.ledger.summary())
	seen := map[string]bool{}
	for _, s := range r.ledger.all() {
		if !s.Confirmed && s.Err != "" && !seen[s.Err[:min(len(s.Err), 60)]] {
			seen[s.Err[:min(len(s.Err), 60)]] = true
			r.t.Logf("not confirmed (%s, %s, update=%v, registered by central=%v): %s", s.User, s.At.Format("15:04:05.000"),
				s.Update, r.registeredOnline(s.Event), s.Err)
		}
	}
	c := r.check()
	r.t.Logf("central: %s", c)
	if !c.ok() {
		r.t.Errorf("invariants broken: %s", c)
	}
	return c
}

// registeredOnline reports whether central answered the event's registration.
func (r *netRun) registeredOnline(event string) bool {
	for _, s := range r.ledger.all() {
		if s.Event == event && !s.Update {
			return s.Confirmed && s.Online
		}
	}
	return false
}

// keepLog copies the hub's log to testresults/adversarial, as the scenario's evidence.
func (r *netRun) keepLog() {
	dir := filepath.Join("..", "..", "testresults", "adversarial")
	os.MkdirAll(dir, 0o755)
	b, _ := os.ReadFile(r.p.Log)
	name := filepath.Join(dir, r.t.Name()+"-"+r.tag+".log")
	if os.WriteFile(name, b, 0o644) == nil {
		r.t.Logf("hub log kept in %s", name)
	}
}

// waits summarises how long clients waited for saves made in [from, to).
func (r *netRun) waits(from, to time.Time) string {
	var ds []time.Duration
	for _, s := range r.ledger.all() {
		if !s.At.Before(from) && s.At.Before(to) {
			ds = append(ds, s.Dur)
		}
	}
	return durStats(ds)
}

func durStats(ds []time.Duration) string {
	if len(ds) == 0 {
		return "none"
	}
	slices.Sort(ds)
	return fmt.Sprintf("%d, median %s, p90 %s, max %s", len(ds), ds[len(ds)/2].Round(time.Millisecond),
		ds[len(ds)*9/10].Round(time.Millisecond), ds[len(ds)-1].Round(time.Millisecond))
}

// read times one search a nurse's Capture makes for the program at the facility.
func (r *netRun) reader() func() (time.Duration, int, string) {
	c := r.e.Web(tk.RoleNurse)
	c.Try("POST", "/api/auth/login", map[string]string{"username": c.User, "password": r.e.M.Password})
	q := url.Values{"program": {r.prog.ID}, "orgUnits": {r.e.M.Facility.ID}, "fields": {"trackedEntity,attributes"}, "pageSize": {"50"}}
	return func() (time.Duration, int, string) {
		t := time.Now()
		st, h, _, _ := c.Try("GET", "/api/tracker/trackedEntities?"+q.Encode(), nil)
		return time.Since(t), st, h.Get("X-Hub-Mode")
	}
}

// calls summarises what the hub asked central: requests per second, imports, pings.
func callStats(calls []tk.Call, d time.Duration) string {
	var imports, pings, faults int
	for _, c := range calls {
		switch {
		case c.Method == "POST" && c.URL.Path == "/api/tracker":
			imports++
		case strings.HasSuffix(c.URL.Path, "/api/system/ping"):
			pings++
		}
		if c.Fault != "" {
			faults++
		}
	}
	return fmt.Sprintf("%d requests in %s (%.1f/s): %d imports, %d pings, %d faulted",
		len(calls), d.Round(time.Second), float64(len(calls))/d.Seconds(), imports, pings, faults)
}
