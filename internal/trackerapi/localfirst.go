package trackerapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// Answering staff from the hub while online. For the programs a country lists in
// facility-hub-config/localReads, the hub answers tracker reads from its own data
// although central is reachable, so screens do not wait on the uplink (stalls and
// lost packets included; docs/CONNECTIVITY.md). Saves still go to central, and the
// hub learns from central's answer (learn), so the next screen shows them. Changes
// made elsewhere reach staff at the hub's next pull.
//
// A read is answered here only when its program is listed, and the hub has finished a
// full pull of that program for the user:
//   - a list names the program (program=);
//   - a single object: an enrollment's or event's own program; a person's every
//     program the hub holds them in (or program= when given);
//   - relationships: the person, enrollment or event they are asked for.
//
// Searches over the user's whole scope (orgUnitMode ACCESSIBLE or CAPTURE) stay with
// central unless that scope is this facility alone. Whatever the hub cannot answer
// (not held, owned elsewhere, a filter it leaves to central) goes on to central.

// localWhileOnline reports whether this read is one the hub answers from its data.
func (a *API) localWhileOnline(sess *core.Session, r *http.Request) bool {
	if r.Method != http.MethodGet || sess == nil || sess.UserID == 0 {
		return false
	}
	set := a.H.LocalReads()
	if len(set.Programs) == 0 {
		return false
	}
	// Listed, and the hub has finished a full pull of it for this user: until then its
	// copy may lack what central would show them (a first pull still running, a
	// program added later).
	listed := func(p string) bool {
		if !set.Has(p) {
			return false
		}
		_, lastFull := a.H.Store.PullState(sess.UserID, p)
		return lastFull != ""
	}
	coll, uid := split(r.URL.Path)
	if collections[coll] == "" {
		return false
	}
	q := r.URL.Query()
	switch strings.ToUpper(q.Get("orgUnitMode") + q.Get("ouMode")) {
	case "ACCESSIBLE", "CAPTURE":
		if !a.H.Access(sess.UserID).FacilityOnly(a.H.Facility()) {
			return false
		}
	case "ALL":
		return false
	}
	if p := q.Get("program"); p != "" {
		return listed(p)
	}
	if uid == "" && coll == "relationships" {
		uid = q.Get("trackedEntity") + q.Get("enrollment") + q.Get("event")
	}
	if uid == "" {
		return false // a list without a program
	}
	return a.programsLocal(uid, listed)
}

// programsLocal: the object's programs are all listed (a person's, every enrollment
// the hub holds of them; at least one).
func (a *API) programsLocal(uid string, listed func(string) bool) bool {
	o := a.H.Index.Get(uid)
	if o == nil {
		return false
	}
	if o.Kind != store.KindTrackedEntity {
		return listed(o.Program)
	}
	enrs := a.H.Index.EnrollmentsOf(uid)
	for _, e := range enrs {
		if !listed(e.Program) {
			return false
		}
	}
	return len(enrs) > 0
}

// serveLocalFirst answers a read from the hub's data; false, with nothing written,
// when the hub's answer is not one it may give for central (anything but 200 or 404),
// so the caller asks central.
func (a *API) serveLocalFirst(w http.ResponseWriter, r *http.Request, sess *core.Session) bool {
	buf := newBufferedResponse()
	a.serveLocal(buf, r, sess, nil)
	if buf.status != http.StatusOK && buf.status != http.StatusNotFound {
		return false
	}
	buf.header.Set("X-Hub-Mode", "local")
	buf.writeTo(w)
	return true
}

// bufferedResponse holds an answer until the hub knows whether to give it.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedResponse() *bufferedResponse {
	return &bufferedResponse{header: http.Header{}, status: http.StatusOK}
}

func (b *bufferedResponse) writeTo(w http.ResponseWriter) {
	maps.Copy(w.Header(), b.header)
	w.WriteHeader(b.status)
	w.Write(b.body.Bytes())
}

func (b *bufferedResponse) Header() http.Header         { return b.header }
func (b *bufferedResponse) WriteHeader(s int)           { b.status = s }
func (b *bufferedResponse) Write(p []byte) (int, error) { return b.body.Write(p) }

// ownRefusedRecord reports whether this read is of a record that holds an open refusal
// of the user's own: a person with their enrollments and events, or an event program's
// event. The hub answers it from its copy, online too, which holds what the user
// entered, so they can correct it in Capture and save it to central again (the
// hub page's "Open in Capture"). Central has not got the refused values, nor a
// refused new registration.
func (a *API) ownRefusedRecord(sess *core.Session, r *http.Request) bool {
	coll, uid := split(r.URL.Path)
	if r.Method != http.MethodGet || sess == nil || sess.UserID == 0 || collections[coll] == "" {
		return false
	}
	if coll == "relationships" && uid == "" {
		q := r.URL.Query()
		uid = q.Get("trackedEntity") + q.Get("enrollment") + q.Get("event")
	}
	rec := a.record(uid)
	if rec == "" || !a.H.Refusals.RecordHasRefused(rec) {
		return false
	}
	uids, _ := a.H.Refusals.OwnObjects(sess.UserID)
	for _, u := range uids {
		if a.record(u) == rec {
			return true
		}
	}
	return false
}

// record is the person an object belongs to, or an event program's event itself.
func (a *API) record(uid string) string {
	o := a.H.Index.Get(uid)
	switch {
	case o == nil:
		return ""
	case o.TE != "":
		return o.TE
	}
	return o.UID
}

// fillRefused completes a save of the user's own refused objects with the hub's copy and
// the refused values, which that copy may lack (refusal.ValuesOf):
// Android Capture sends only the fields changed since its last sync, and the hub took
// the refused version, so a fix of one field would reach central without the others,
// and a new record would be created from that field alone (FINDINGS.md, "Fixed from
// Android"). Others' saves go as sent: the hub's copy holds what the author entered.
func (a *API) fillRefused(sess *core.Session, r *http.Request, body []byte) []byte {
	var p tracker.M
	if r.Method != http.MethodPost || strings.TrimSuffix(r.URL.Path, "/") != "/api/tracker" ||
		r.URL.Query().Get("importStrategy") == "DELETE" || sess.UserID == 0 || json.Unmarshal(body, &p) != nil {
		return body
	}
	items := tracker.Flatten(p)
	var own []string
	asked, filled := false, false
	for _, it := range items {
		o := a.H.Index.Get(it.UID)
		if o == nil || o.SyncState != store.SyncRejected || o.Stub {
			continue
		}
		if !asked {
			own, _ = a.H.Refusals.OwnObjects(sess.UserID)
			asked = true
		}
		if slices.Contains(own, it.UID) {
			refused, err := a.H.Refusals.ValuesOf(it.UID)
			if err != nil {
				slog.Error("reading the refused values of a record being fixed", "uid", it.UID, "err", err)
				continue // sent as it is, the refusal stays open
			}
			it.Data, filled = tracker.Merge(tracker.Merge(a.H.Index.Full(o), refused), it.Data), true
		}
	}
	if !filled {
		return body
	}
	flat := tracker.M{}
	for _, it := range items {
		key := map[string]string{store.KindTrackedEntity: "trackedEntities", store.KindEnrollment: "enrollments",
			store.KindEvent: "events", store.KindRelationship: "relationships"}[it.Kind]
		l, _ := flat[key].([]any)
		flat[key] = append(l, it.Data)
	}
	out, err := json.Marshal(flat)
	if err != nil {
		return body
	}
	return out
}

// createRefused sends an update (Capture's save of an edit) as CREATE_AND_UPDATE when
// it holds only the user's own open refusals: central may never have had them (a new
// event or enrollment it refused), and an update of what it lacks fails (E1032, E1081).
func (a *API) createRefused(sess *core.Session, r *http.Request, body []byte) {
	q := r.URL.Query()
	var p tracker.M
	if coll, _ := split(r.URL.Path); r.Method != http.MethodPost || coll != "" || q.Get("importStrategy") != "UPDATE" ||
		sess.UserID == 0 || json.Unmarshal(body, &p) != nil {
		return
	}
	items := tracker.Flatten(p)
	own, _ := a.H.Refusals.OwnObjects(sess.UserID)
	for _, it := range items {
		if !slices.Contains(own, it.UID) {
			return
		}
	}
	if len(items) > 0 {
		q.Set("importStrategy", "CREATE_AND_UPDATE")
		r.URL.RawQuery = q.Encode()
	}
}
