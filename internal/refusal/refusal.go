// Package refusal keeps the hub's refused and blocked changes (GLOSSARY.md): what
// central refused at the push, what waits for a refused change, when each closes, and
// what is sent again. It is the only code that writes or reads an issue's stored
// reason and the "blocked by <uid>" message; the store keeps the rows, and sync does
// what goes to and from central (reporting, Resend and Discard instructions).
//
// Design: docs/design/2026-11-04-refused-changes.md.
package refusal

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/aggregate"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// blockedPrefix starts a blocked change's message. The Facility Hub app reads it
// (apps/facility-hub/src/hubs/issues.ts), and tracker.OutgoingMessage lets it leave
// the hub unmasked, so it does not change.
const blockedPrefix = "blocked by "

// Reason is why a change is refused or blocked, as the hub stores it with the issue.
type Reason struct {
	// Message is central's message, or one the hub wrote; empty for a blocked change.
	Message string
	// Reports are central's error reports, or the hub's own (NO_LOGIN).
	Reports []tracker.ErrorReport
	// BlockedBy is the refused change this one waits for.
	BlockedBy string
	// Edit is a refused aggregate edit; Note a refused note.
	Edit *aggregate.Edit
	Note tracker.M
}

// Blocked is the reason of a change that waits for the refused change by.
func Blocked(by string) Reason { return Reason{BlockedBy: by} }

// Refused is a reason with one error report, as the hub writes for aggregate edits,
// notes and authors who cannot log in.
func Refused(code, message string) Reason {
	return Reason{Message: message, Reports: []tracker.ErrorReport{{ErrorCode: code, Message: message}}}
}

// Text is the message as stored: "blocked by <uid>" for a blocked change.
func (r Reason) Text() string {
	if r.BlockedBy != "" {
		return blockedPrefix + r.BlockedBy
	}
	return r.Message
}

// Codes are central's error codes, "none" for a report without one or no report at
// all: what the heartbeat and Resend group refusals by.
func (r Reason) Codes() map[string]bool {
	codes := map[string]bool{}
	for _, rep := range r.Reports {
		codes[cmp.Or(rep.ErrorCode, "none")] = true
	}
	if len(codes) == 0 {
		codes["none"] = true
	}
	return codes
}

// stored is the issue's sealed JSON. Its form is older than this package: issues
// written before it read the same.
type stored struct {
	Message string          `json:"message"`
	Reports []storedReport  `json:"errorReports"`
	Edit    *aggregate.Edit `json:"edit,omitempty"`
	Note    tracker.M       `json:"note,omitempty"`
}

type storedReport struct {
	Message     string `json:"message"`
	ErrorCode   string `json:"errorCode"`
	TrackerType string `json:"trackerType,omitempty"`
	UID         string `json:"uid,omitempty"`
}

func (r Reason) encode() []byte {
	s := stored{Message: r.Text(), Reports: []storedReport{}, Edit: r.Edit, Note: r.Note}
	for _, rep := range r.Reports {
		s.Reports = append(s.Reports, storedReport(rep))
	}
	b, _ := json.Marshal(s)
	return b
}

func decode(b []byte) Reason {
	var s stored
	json.Unmarshal(b, &s)
	r := Reason{Message: s.Message, Edit: s.Edit, Note: s.Note}
	for _, rep := range s.Reports {
		r.Reports = append(r.Reports, tracker.ErrorReport(rep))
	}
	if by, ok := strings.CutPrefix(s.Message, blockedPrefix); ok {
		r.Message, r.BlockedBy = "", by
	}
	return r
}

// Refusal is one open or closed issue: a refused or blocked change.
type Refusal struct {
	ID, OutboxSeq int64
	// Object is the refused object's UID, or an aggregate edit's cell key.
	Object string
	// Kind is the object's kind, store.OutboxAggregate or store.OutboxNote.
	Kind       string
	User       int64
	At         string // when central refused it, by central's clock
	ReportedAt string // when it was reported to facility-hub-issues on central, "" if not yet
	Why        Reason
	// Program is the refused object's programme ("" for an aggregate edit or a note).
	Program string
	// Superseded: central changed the object after the refusal; the hub shows
	// central's version, and the change waits for a hub manager.
	Superseded bool
}

// Edit reports whether the refusal is an aggregate edit's or a note's, which mark no
// object and close with their outbox entry.
func (f *Refusal) Edit() bool { return f.Kind == store.OutboxAggregate || f.Kind == store.OutboxNote }

// Refusals is the hub's record of refused and blocked changes.
type Refusals struct {
	s    *store.Store
	ix   *tracker.Index
	zone func() *time.Location
}

// New keeps refusals in s; ix gives the objects and what they hold, zone central's
// time zone, for central's update times.
func New(s *store.Store, ix *tracker.Index, zone func() *time.Location) *Refusals {
	return &Refusals{s: s, ix: ix, zone: zone}
}

// --- writing ------------------------------------------------------------------------

// Refuse records that central refused the object it from outbox entry seq, or that it
// is blocked: the object is marked rejected and gets its issue, in one transaction. at
// is when central refused it (its answer's Date), "" for now. Refused again after a
// resend, it keeps the issue it has, with the new reason and time.
func (r *Refusals) Refuse(seq int64, it *tracker.Item, user int64, why Reason, at string) error {
	return r.s.RejectObject(seq, it.UID, it.Kind, user, why.encode(), at)
}

// RefuseEdit records a refused aggregate edit (key, its cell) or note (key, its
// record): kind store.OutboxAggregate or store.OutboxNote. It marks no object: the
// issue stays open while the outbox entry is refused.
func (r *Refusals) RefuseEdit(seq int64, key, kind string, user int64, why Reason) error {
	return r.s.AddIssue(seq, key, kind, user, why.encode(), "")
}

// Waiting are the blocked changes that wait for the refused objects among uids, those
// of objects not in uids themselves: when the author saves a fixed version of a refused
// object, what it blocked is sent again (Resend). An older refusal of a blocked object,
// for another reason, is not among them: its values may be older than central's (review
// O-05). A relationship waits for either of its ends, and so for the person or
// enrollment that holds an end.
func (r *Refusals) Waiting(uids map[string]bool) ([]*Refusal, error) {
	// First the objects, which costs little when nothing is refused, as mostly.
	var blocked []string
	for uid := range uids {
		o := r.ix.Get(uid)
		if o == nil || o.SyncState != store.SyncRejected {
			continue
		}
		under := slices.Concat(r.ix.EnrollmentsOf(uid), r.ix.EventsOfTE(uid), r.ix.EventsOf(uid))
		for _, end := range append([]*tracker.Obj{o}, under...) {
			under = append(under, r.ix.RelationshipsOf(end.UID)...)
		}
		for _, k := range under {
			if k.SyncState == store.SyncRejected && !uids[k.UID] && !slices.Contains(blocked, k.UID) {
				blocked = append(blocked, k.UID)
			}
		}
	}
	if len(blocked) == 0 {
		return nil, nil
	}
	set, err := r.Open()
	if err != nil {
		return nil, err
	}
	waiting := set.follow(map[int64]bool{}, slices.Collect(maps.Keys(uids)), func(string) bool { return true })
	return slices.DeleteFunc(waiting, func(f *Refusal) bool { return !slices.Contains(blocked, f.Object) }), nil
}

// Resend sends the refused changes in fs again, and nothing else of the saves that hold
// them (a Resend from the Facility Hub app, or what Waiting found). With as other than 0, those whose author
// cannot log in go as that user; the others stay their author's (review O-12). It
// returns the outbox entries requeued.
func (r *Refusals) Resend(fs []*Refusal, as int64) (int, error) {
	var own, reassigned []store.OutboxObject
	for _, f := range fs {
		o := store.OutboxObject{Seq: f.OutboxSeq, UID: f.Object}
		author, err := r.s.UserByID(f.User)
		if err != nil {
			return 0, err
		}
		if as != 0 && (author == nil || author.CannotPush()) {
			reassigned = append(reassigned, o)
		} else {
			own = append(own, o)
		}
	}
	n, err := r.s.Requeue(own, 0)
	if err != nil {
		return n, err
	}
	m, err := r.s.Requeue(reassigned, as)
	return n + m, err
}

// Discarded closes refused changes that were thrown away (the hub's copies of their
// objects already replaced), and no other refusal of the same objects. An outbox entry
// with nothing left refused is kept store.SentOutboxKept, then pruned.
func (r *Refusals) Discarded(fs []*Refusal) error {
	saves := make([]store.OutboxObject, len(fs))
	for i, f := range fs {
		saves[i] = store.OutboxObject{Seq: f.OutboxSeq, UID: f.Object}
	}
	_, err := r.s.DiscardOutbox(saves)
	return err
}

// KeepsOther reports whether the object uid stays refused in a save that none of fs is
// about, when fs are discarded.
func (r *Refusals) KeepsOther(uid string, fs []*Refusal) (bool, error) {
	_, refused, err := r.s.SavesOf(uid)
	return slices.ContainsFunc(refused, func(seq int64) bool {
		return !slices.ContainsFunc(fs, func(f *Refusal) bool { return f.Object == uid && f.OutboxSeq == seq })
	}), err
}

// --- what blocks what ---------------------------------------------------------------

// Parents are the objects a tracker object needs on central before it: an
// enrollment's person, an event's enrollment, a relationship's two ends.
func Parents(it *tracker.Item) []string {
	switch it.Kind {
	case store.KindEnrollment:
		return []string{it.TE}
	case store.KindEvent:
		return []string{it.Enrollment}
	case store.KindRelationship:
		return []string{it.From.UID, it.To.UID}
	}
	return nil
}

// BlockerOf is the parent of it that is refused, "" when none: one refused earlier in
// the same entry (refusedHere), or held refused by the hub from another save. One sent
// along in the entry (sentHere) blocks nothing: central decides on both.
func (r *Refusals) BlockerOf(it *tracker.Item, refusedHere, sentHere map[string]bool) string {
	for _, p := range Parents(it) {
		if refusedHere[p] {
			return p
		}
		if o := r.ix.Get(p); o != nil && o.SyncState == store.SyncRejected && !sentHere[p] {
			return p
		}
	}
	return ""
}

// WaitsFor are the changes f waits for: the one that blocked it, or for central's
// E5000 ("cannot be created because its parent could not be"), its enrollment and
// person, the nearer first, or a relationship's refused ends.
func (r *Refusals) WaitsFor(f *Refusal) []string {
	if f.Why.BlockedBy != "" {
		return []string{f.Why.BlockedBy}
	}
	if !f.Why.Codes()["E5000"] {
		return nil
	}
	o := r.ix.Get(f.Object)
	if o == nil {
		return nil
	}
	var out []string
	if o.Kind == store.KindRelationship {
		for _, side := range []string{"from", "to"} {
			m, _ := o.Data[side].(tracker.M)
			if end := r.ix.Get(tracker.RelRef(m).UID); end != nil && end.SyncState == store.SyncRejected {
				out = append(out, end.UID)
			}
		}
		return out
	}
	for _, p := range []string{o.Enrollment, o.TE} {
		if p != "" && p != o.UID {
			out = append(out, p)
		}
	}
	return out
}

// OpenSet is the open refusals at one moment, with what each blocks.
type OpenSet struct {
	All     []*Refusal
	blocked map[string][]*Refusal // by the object they wait for
}

// Open reads every open refusal, newest first.
func (r *Refusals) Open() (*OpenSet, error) {
	all, err := r.read(r.s.UnresolvedIssues(100000))
	if err != nil {
		return nil, err
	}
	set := &OpenSet{All: all, blocked: map[string][]*Refusal{}}
	for _, f := range all {
		for _, p := range r.WaitsFor(f) {
			set.blocked[p] = append(set.blocked[p], f)
		}
	}
	return set, nil
}

// With returns the open refusals pick chooses, with every change that waits for them,
// newest first.
func (set *OpenSet) With(pick func(*Refusal) bool) []*Refusal {
	sel, objects := set.picked(pick)
	return set.follow(sel, objects, func(string) bool { return true })
}

// ToDiscard is With for a Discard: what waits for an object that keeps another refusal
// stays, since it still waits for that one.
func (set *OpenSet) ToDiscard(pick func(*Refusal) bool) []*Refusal {
	sel, objects := set.picked(pick)
	return set.follow(sel, objects, func(object string) bool {
		return !slices.ContainsFunc(set.All, func(f *Refusal) bool { return f.Object == object && !sel[f.ID] })
	})
}

// picked are the refusals pick chooses, by issue number, and their objects.
func (set *OpenSet) picked(pick func(*Refusal) bool) (map[int64]bool, []string) {
	sel := map[int64]bool{}
	var objects []string
	for _, f := range set.All {
		if pick(f) {
			sel[f.ID] = true
			objects = append(objects, f.Object)
		}
	}
	return sel, objects
}

// follow adds to sel, by issue number, every change that waits for the objects in queue,
// and for the objects of those changes, as far as through says. It returns the refusals
// in sel, newest first.
func (set *OpenSet) follow(sel map[int64]bool, queue []string, through func(object string) bool) []*Refusal {
	seen := map[string]bool{}
	for ; len(queue) > 0; queue = queue[1:] {
		if seen[queue[0]] || !through(queue[0]) {
			continue // not through yet: another refusal of it may still be added
		}
		seen[queue[0]] = true
		for _, f := range set.blocked[queue[0]] {
			sel[f.ID] = true
			queue = append(queue, f.Object)
		}
	}
	return slices.DeleteFunc(slices.Clone(set.All), func(f *Refusal) bool { return !sel[f.ID] })
}

// --- closing ------------------------------------------------------------------------

// Accepted records that central accepted the object it from outbox entry seq, or from a
// save made online (store.SavedOnline). The refusals of earlier saves of the object
// close when this save covers their fields: the author corrected them, or a colleague
// decided on them since. One it does not cover stays open, superseded, or a colleague's
// save of another field would drop a correction that is not on central (review O-06).
func (r *Refusals) Accepted(seq int64, it *tracker.Item) error {
	known, refused, err := r.s.SavesOf(it.UID)
	if err != nil || (!known && seq == store.SavedOnline) {
		return err
	}
	var covered []int64
	for _, old := range refused {
		if old < seq && r.covers(it, old) {
			covered = append(covered, old)
		}
	}
	return r.s.AcceptObject(seq, it.UID, covered)
}

// ValuesOf are the refused values that complete the fix of o by user, a later save's over
// an earlier's: all of the save refused last, if it is the user's, and of the others those
// the hub's copy still shows. The copy can be central's instead (a refusal superseded and
// refused again, a save restored from the USB stick). A value of an earlier refused save
// that it no longer shows was replaced since, mostly by a colleague: the fix does not put
// it back, nor cover it, so that refusal stays open for a hub manager. The same goes for a
// value that a later save still waits to send: the fix would go after that one. So does one
// of a save that cannot be read.
func (r *Refusals) ValuesOf(o *tracker.Obj, user int64) (tracker.M, error) {
	_, refused, err := r.s.SavesOf(o.UID)
	if err != nil {
		return nil, err
	}
	last, author, err := r.s.LastRefusal(o.UID)
	if err != nil {
		return nil, err
	}
	person := o.UID
	if o.Kind == store.KindEnrollment {
		person = o.TE // whose attributes a save may hold under the enrollment
	}
	var waiting []int64
	for _, uid := range []string{o.UID, person} {
		seqs, err := r.s.EarlierPendingSeqsFor(store.SavedOnline, uid)
		if err != nil {
			return nil, err
		}
		waiting = append(waiting, seqs...)
	}
	var values tracker.M
	for _, seq := range refused {
		v := r.sent(seq, o.UID)
		if seq != last || author != user {
			v = shownOf(v, r.ix.Full(o))
		}
		for _, w := range waiting {
			if w > seq {
				v = Without(Without(v, r.sent(w, o.UID)), tracker.M{"attributes": r.sent(w, person)["attributes"]})
			}
		}
		values = tracker.Merge(values, v)
	}
	return values, nil
}

// WithoutRefused is the hub's copy full of the object uid without the fields any refused
// save of it holds: what is central's in it. nil when that cannot be read.
func (r *Refusals) WithoutRefused(uid string, full tracker.M) tracker.M {
	_, refused, err := r.s.SavesOf(uid)
	if err != nil {
		return nil
	}
	for _, seq := range refused {
		save := r.sent(seq, uid)
		if save == nil {
			return nil
		}
		full = Without(full, save)
	}
	return full
}

// sent is what the entry seq holds for the object uid, nil when it cannot be read.
func (r *Refusals) sent(seq int64, uid string) tracker.M {
	b, err := r.s.OutboxPayload(seq)
	var p tracker.M
	if err != nil || json.Unmarshal(b, &p) != nil {
		return nil
	}
	items := tracker.Flatten(p)
	if i := slices.IndexFunc(items, func(x *tracker.Item) bool { return x.UID == uid }); i >= 0 {
		return items[i].Data
	}
	return nil
}

// covers reports whether the save it sets every field the entry seq holds for the same
// object. An entry that cannot be read is not covered.
func (r *Refusals) covers(it *tracker.Item, seq int64) bool {
	old := r.sent(seq, it.UID)
	return old != nil && !Enters(Without(old, it.Data))
}

// notEntered are the fields of a payload that name the record or say when and by whom
// it was written: no change of theirs is lost with a refusal.
var notEntered = []string{"trackedEntity", "trackedEntityType", "enrollment", "event", "relationship", "program", "programStage",
	"orgUnit", "programOwners", "createdAt", "createdAtClient", "createdBy", "updatedAt", "updatedAtClient", "updatedBy", "storedBy",
	"deleted"}

// listKeys are the lists of a payload whose items are fields of their own, with what
// identifies one.
var listKeys = map[string]string{"attributes": "attribute", "dataValues": "dataElement", "notes": "note"}

// Without is m without the fields save holds, whatever their values: each attribute, data
// value and note by its identifier, any other field by its name. What names the record
// stays (notEntered).
func Without(m, save tracker.M) tracker.M {
	out := maps.Clone(m)
	for k, v := range save {
		key, isList := listKeys[k]
		switch {
		case slices.Contains(notEntered, k):
		case !isList:
			delete(out, k)
		case out[k] != nil:
			has := map[string]bool{}
			for _, x := range asList(v) {
				has[tracker.Str(x, key)] = true
			}
			left := []any{}
			for _, x := range asList(out[k]) {
				if id := tracker.Str(x, key); id == "" || !has[id] {
					left = append(left, x)
				}
			}
			out[k] = left
		}
	}
	return out
}

// Enters reports whether m holds anything a user entered.
func Enters(m tracker.M) bool {
	for k, v := range m {
		if _, isList := listKeys[k]; v != nil && !slices.Contains(notEntered, k) && (!isList || len(asList(v)) > 0) {
			return true
		}
	}
	return false
}

// shownOf are the fields of save that have the same value in shown.
func shownOf(save, shown tracker.M) tracker.M {
	out := tracker.M{}
	for k, v := range save {
		key, isList := listKeys[k]
		if !isList {
			if reflect.DeepEqual(v, shown[k]) {
				out[k] = v
			}
			continue
		}
		var same []any
		for _, x := range asList(v) {
			if slices.ContainsFunc(asList(shown[k]), func(s tracker.M) bool {
				return s[key] == x[key] && fmt.Sprint(s["value"]) == fmt.Sprint(x["value"])
			}) {
				same = append(same, x)
			}
		}
		if len(same) > 0 {
			out[k] = same
		}
	}
	return out
}

func asList(v any) []tracker.M {
	arr, _ := v.([]any)
	var out []tracker.M
	for _, x := range arr {
		if m, ok := x.(tracker.M); ok {
			out = append(out, m)
		}
	}
	return out
}

// Supersedes reports whether central's version of an object the hub holds as refused
// changed after central refused the hub's: someone fixed or changed it on central, and
// the hub's copy takes central's version. The refusal stays open as superseded: the
// change may be unrelated, and the refused values, kept in the outbox entry, wait for
// a hub manager to resend or discard them (docs/FINDINGS.md, "Refused changes"). One
// second of margin: the refusal time comes from central's Date header, in whole
// seconds.
func (r *Refusals) Supersedes(uid string, central tracker.M) bool {
	at, err := time.Parse(time.RFC3339Nano, r.s.RefusedAt(uid))
	if err != nil {
		return false
	}
	upd, err := time.ParseInLocation(tracker.DHIS2Layout, tracker.Str(central, "updatedAt"), r.zone())
	if err != nil {
		return false
	}
	return upd.After(at.Add(time.Second))
}

// ReportAgain has a superseded object's issues reported to central again, so that
// the issue on central says it is superseded. It runs in the transaction that marks
// the object superseded.
func (r *Refusals) ReportAgain(tx *sql.Tx, uid string) error {
	return r.s.ReportIssuesAgain(tx, uid)
}

// Closed is an issue no longer open: removed from central (if reported) and here, so
// that both hold what is stuck now.
type Closed struct {
	ID       int64
	Reported bool
}

// Closed lists the issues no longer open: the change was sent again and accepted,
// covered by a later save, discarded or closed as moot, or the aggregate edit's or note's entry is no longer
// refused.
func (r *Refusals) Closed() ([]Closed, error) {
	ids, reported, err := r.s.ResolvedIssues()
	out := make([]Closed, len(ids))
	for i := range ids {
		out[i] = Closed{ids[i], reported[i]}
	}
	return out, err
}

// Drop removes a closed issue.
func (r *Refusals) Drop(id int64) error { return r.s.DeleteIssue(id) }

// Reported notes that an issue is in facility-hub-issues on central.
func (r *Refusals) Reported(id int64) error { return r.s.MarkIssueReported(id) }

// --- reading ------------------------------------------------------------------------

// Unreported are the issues not yet reported to central, newest first.
func (r *Refusals) Unreported(limit int) ([]*Refusal, error) { return r.read(r.s.Issues(true, limit)) }

// Recent are the newest issues, open or closed, for the hub's page.
func (r *Refusals) Recent(limit int) ([]*Refusal, error) { return r.read(r.s.Issues(false, limit)) }

// OpenOf are one author's open refusals, newest first: the hub's page shows staff
// their own.
func (r *Refusals) OpenOf(user int64, limit int) ([]*Refusal, error) {
	return r.read(r.s.OpenIssuesOf(user, limit))
}

// OwnObjects are the objects of one author's open refusals, without reading the
// reasons.
func (r *Refusals) OwnObjects(user int64) ([]string, error) { return r.s.OpenIssueObjectsOf(user) }

// RecordHasRefused reports whether a record (a person, or an event program's event)
// holds a refused object; cheap, for the records that do not.
func (r *Refusals) RecordHasRefused(record string) bool { return r.s.RecordHasRejected(record) }

// Count is the number of issues the hub keeps, open or closed but not yet removed.
func (r *Refusals) Count() int { return r.s.CountIssues() }

func (r *Refusals) read(issues []*store.Issue, err error) ([]*Refusal, error) {
	if err != nil {
		return nil, err
	}
	out := make([]*Refusal, len(issues))
	for i, is := range issues {
		f := &Refusal{ID: is.ID, OutboxSeq: is.OutboxSeq, Object: is.ObjectUID, Kind: is.Kind, User: is.UserID,
			At: is.CreatedAt, ReportedAt: is.ReportedCentralAt, Why: decode(is.Error)}
		if !f.Edit() {
			if o := r.ix.Get(is.ObjectUID); o != nil {
				f.Program, f.Superseded = o.Program, o.SyncState == store.SyncSuperseded
			}
		}
		out[i] = f
	}
	return out, nil
}
