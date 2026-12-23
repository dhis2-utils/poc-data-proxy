package core

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/dhis2/facility-hub/internal/refusal"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// From is the kind of central answer StoreCentral holds.
type From int

const (
	// Pulled: a pull for the facility (spec 11.3). Central scoped it to the facility
	// already, and its records are whole for the pull's scope.
	Pulled From = iota
	// Read: an online read through the hub. Only what the facility owns is stored, and
	// a list the answer leaves out (a narrow fields list) stays as the hub holds it
	// (review R-28).
	Read
	// Saved: what central persisted of a save sent through the hub online. The payload
	// is the client's, not central's answer, so its lists add to the hub's copy.
	Saved
	// Discarded: central's versions, or tombstones, of refused objects a hub manager
	// discarded in the Facility Hub app. They are the facility's already.
	Discarded
)

// Answer says what a payload given to StoreCentral is.
type Answer struct {
	From From
	// Program is the program the request named, or the pull's scope ("tet:<type>"); ""
	// for none. It decides which attributes the answer covers.
	Program string
	// Objects: for Saved, whether central persisted each object sent; for Discarded,
	// the objects discarded. Their refused copies are replaced.
	Objects map[string]bool
}

// StoreCentral stores what central said to a user, with origin=central, and adds the
// user to its visibility set (spec 8.2, 11.3). It returns the UIDs stored.
//
// A record with a change waiting in the outbox keeps the hub's version until it is
// pushed; so does a refused one, until central's version supersedes the refusal
// (refusal.Supersedes), or a Saved or Discarded answer replaces it. Where central's
// answer, not a client's save, holds an event's data values or a person's attributes,
// the values it leaves out are gone on central and go here too: all data values, and
// the attributes the answer covers (those of Program, or without one those of the
// person's type). Central leaves a cleared value out of its answer (checked on
// 2.42.7.1 and 2.43.2.1, 2 December 2026).
//
// A Saved answer also sends again what waited for the refused objects central now
// took, and shares what it stored by the local rules (ShareByRules).
func (h *Hub) StoreCentral(userID int64, payload tracker.M, a Answer) ([]string, error) {
	if a.From != Saved {
		return h.upsertCentral(userID, payload, a)
	}
	// The payload is the client's: what the hub owns stays the hub's (review R-02).
	tracker.StripHubOwned(payload, h.CentralTime(time.Now()))
	// Central took a newer version of these objects from this save: the refusals it
	// covers close (refusal.Accepted), and what waited for the objects is sent again, as
	// a retry from the Facility Hub app sends it.
	waiting, werr := h.Refusals.Waiting(persistedOnly(a.Objects))
	if werr != nil {
		slog.Error("reading what waits for the saved objects", "err", werr) // it stays refused, to resend
	}
	uids, err := h.upsertCentral(userID, payload, a)
	for _, it := range tracker.Flatten(payload) {
		if !a.Objects[it.UID] {
			continue
		}
		if err := h.Refusals.Accepted(store.SavedOnline, it); err != nil {
			slog.Error("closing the refusals an online save covers", "uid", it.UID, "err", err) // they stay open
		}
	}
	if err := h.dropReplaced(waiting, payload, a.Objects); err != nil {
		slog.Error("the saves that waited for a fix stay refused: taking out what it replaced", "err", err)
	} else if n, _ := h.Refusals.Resend(waiting, 0); n > 0 {
		h.TriggerSync()
	}
	if err == nil {
		h.ShareByRules(uids)
	}
	return uids, err
}

// dropReplaced takes a person's attributes that an online save set, in payload, out of
// the older enrollments that waited for the person and are to be sent again: sent after
// it, they would put back what the fix replaced. The rest of the enrollments goes.
func (h *Hub) dropReplaced(waiting []*refusal.Refusal, payload tracker.M, persisted map[string]bool) error {
	set := map[string]map[string]bool{} // by person, the attributes set
	if len(waiting) > 0 {
		for _, it := range tracker.Flatten(payload) {
			if !persisted[it.UID] || !holdsAttributes(it) {
				continue
			}
			te := h.personOf(it)
			if set[te] == nil {
				set[te] = map[string]bool{}
			}
			for _, a := range listOf(it.Data["attributes"]) {
				set[te][tracker.Str(a, "attribute")] = true
			}
		}
	}
	for _, f := range waiting {
		o := h.Index.Get(f.Object)
		if o == nil || o.Kind != store.KindEnrollment || len(set[o.TE]) == 0 {
			continue
		}
		b, err := h.Store.OutboxPayload(f.OutboxSeq)
		var save tracker.M
		if err != nil || json.Unmarshal(b, &save) != nil {
			continue // damaged: refused at its turn
		}
		without := func(m tracker.M) (dropped bool) {
			attrs, _ := m["attributes"].([]any)
			kept := slices.DeleteFunc(slices.Clone(attrs), func(x any) bool {
				a, _ := x.(tracker.M)
				return set[o.TE][tracker.Str(a, "attribute")]
			})
			if len(kept) == len(attrs) {
				return false
			}
			m["attributes"] = kept
			return true
		}
		dropped := false
		for _, e := range listOf(save["enrollments"]) { // an entry's payload is flat
			dropped = tracker.Str(e, "enrollment") == o.UID && without(e) || dropped
		}
		if !dropped {
			continue
		}
		if b, err = json.Marshal(save); err != nil {
			return err
		}
		full := maps.Clone(h.Index.Full(o))
		without(full)
		shown := o.WithData(full)
		if err := h.Store.Tx(context.Background(), func(tx *sql.Tx) error {
			if err := h.Store.ReplaceTrackerPayload(tx, f.OutboxSeq, b); err != nil {
				return err
			}
			return h.Store.PutObject(tx, shown.ToStore())
		}); err != nil {
			return err
		}
		h.Index.Put(shown)
	}
	return nil
}

// persistedOnly are the objects central persisted, of those a save sent.
func persistedOnly(persisted map[string]bool) map[string]bool {
	out := map[string]bool{}
	for uid, ok := range persisted {
		if ok {
			out[uid] = true
		}
	}
	return out
}

// upsertCentral stores the objects of central's answer that are the facility's, each
// decided by take, and shows userID all of them (StoreCentral).
func (h *Hub) upsertCentral(userID int64, payload tracker.M, a Answer) ([]string, error) {
	if h.Facility() == "" || !h.Store.Unlocked() {
		return nil, nil
	}
	u := h.newUpsert(payload, a)
	for _, it := range u.items {
		if tracker.ValidUID(it.UID) {
			u.take(it)
		}
	}
	if err := u.write(userID); err != nil {
		return nil, err
	}
	var uids []string
	for _, o := range u.objs {
		if o.Kind != visibilityOnly {
			h.Index.Put(o)
		}
		uids = append(uids, o.UID)
	}
	wasLocal := slices.DeleteFunc(u.wasLocal, func(uid string) bool { return u.batch[uid].Kind == visibilityOnly })
	if len(wasLocal) > 0 {
		h.ShareByRules(wasLocal)
	}
	return uids, nil
}

// visibilityOnly is the kind of an object in upsert.objs of which only the user's
// visibility is stored: the hub's copy stays as it is.
const visibilityOnly = "visibility-only"

// upsert is one answer from central on its way into the store.
type upsert struct {
	h        *Hub
	a        Answer
	facility string
	items    []*tracker.Item
	known    map[string]*tracker.Obj // held already: the items, and what they refer to
	fulls    map[string]tracker.M    // full payloads of the items held already
	owners   map[string]string       // te|program -> org unit, as this answer has it
	stubbed  map[string]bool         // enrollments kept as stubs (tracker retention)

	// What take decided.
	batch     map[string]*tracker.Obj // the objects taken, as the hub will hold them
	skipped   map[string]bool         // enrollments another facility owns
	objs      []*tracker.Obj          // to store
	supersede []string                // refused objects whose refusal central's version supersedes now
	// Objects written on this hub that central's copy now replaces: pushed, and listed
	// by this user's pull first. As local objects every user the hub's rules allow
	// could read them; as central's, only users whose pull listed them. Pulls run per
	// access group, so the author's own may come later in the cycle, and until then
	// she was refused her own record (M2, PENDING.md item 30). They are shared by the
	// rules once stored, as an online save is (ShareByRules); each user's own full
	// pull then settles what central shows them.
	wasLocal []string
}

// newUpsert reads everything the answer refers to in one go, with the payloads merges
// need.
func (h *Hub) newUpsert(payload tracker.M, a Answer) *upsert {
	u := &upsert{h: h, a: a, facility: h.Facility(), items: tracker.Flatten(payload),
		batch: map[string]*tracker.Obj{}, skipped: map[string]bool{}}
	getMany := func(uids []string) map[string]*tracker.Obj {
		return h.Index.GetMany(slices.DeleteFunc(uids, func(uid string) bool { return uid == "" }))
	}
	var refs []string
	for _, it := range u.items {
		refs = append(refs, it.UID, it.TE, it.Enrollment, it.From.UID, it.To.UID)
	}
	u.known = getMany(refs)
	// An online read with a narrow fields list leaves out the parents and program:
	// they do not change, so the stored ones stay (review R-28).
	var parents []string
	var olds []*tracker.Obj
	for _, it := range u.items {
		old := u.known[it.UID]
		if old == nil {
			continue
		}
		olds = append(olds, old)
		if it.TE == "" || it.Enrollment == "" {
			it.TE, it.Enrollment = cmp.Or(it.TE, old.TE), cmp.Or(it.Enrollment, old.Enrollment)
			parents = append(parents, it.TE, it.Enrollment)
		}
	}
	maps.Copy(u.known, getMany(parents))
	u.fulls = h.Index.FullMany(olds)
	u.owners = answerOwners(u.items)
	u.stubbed = h.stubOld(u.items, func(uid string) *tracker.Obj { return u.known[uid] })
	return u
}

// answerOwners are the program owners (te|program -> org unit) central reports in this
// answer.
func answerOwners(items []*tracker.Item) map[string]string {
	owners := map[string]string{}
	for _, it := range items {
		if it.Kind == store.KindTrackedEntity {
			for _, po := range listOf(it.Data["programOwners"]) {
				// Without either (a narrow fields list) it says nothing about ownership.
				if program, ou := tracker.Str(po, "program"), tracker.Str(po, "orgUnit"); program != "" && ou != "" {
					owners[it.UID+"|"+program] = ou
				}
			}
		}
	}
	return owners
}

// ownerOf is the org unit that owns the person in the program: as central reports it in
// this answer, else as last known. An enrollment owned elsewhere is not the
// facility's, even when the person was registered or enrolled here: a user may have
// read it online through temporary ownership ("break the glass"), which must not
// outlive the connection.
func (u *upsert) ownerOf(te, program string) string {
	if ou, ok := u.owners[te+"|"+program]; ok {
		return ou
	}
	return tracker.ProgramOwner(u.known[te], program)
}

// owned reports whether the object is the facility's: taken from this answer, or held.
func (u *upsert) owned(uid string) bool {
	if u.batch[uid] != nil {
		return true
	}
	o := u.known[uid]
	return o != nil && o.OwnerOrgUnit == u.facility
}

// take decides what the hub keeps of one object of the answer.
func (u *upsert) take(it *tracker.Item) {
	old := u.known[it.UID]
	o := u.object(it, old)
	if !u.ofFacility(it, o) {
		return
	}
	switch {
	case old == nil:
		o.Data = u.answer(nil, it)
	case u.keepsHubCopy(it, old):
		u.keep(old)
		return
	default:
		u.followRefusal(o, old)
		if !u.merge(o, it, old) {
			u.keep(old)
			return
		}
		o.TET = cmp.Or(o.TET, old.TET)
	}
	u.stampTimes(o)
	if old != nil && old.Origin == store.OriginLocal {
		u.wasLocal = append(u.wasLocal, it.UID)
	}
	u.batch[it.UID] = o
	u.objs = append(u.objs, o)
}

// keep leaves the hub's copy as it is; only that central showed it to the user is
// recorded.
func (u *upsert) keep(old *tracker.Obj) {
	u.objs = append(u.objs, &tracker.Obj{UID: old.UID, Kind: visibilityOnly, Slot: old.Slot})
	u.batch[old.UID] = old
}

// object is the item as an object of the facility, without its data. What a narrow
// answer leaves out comes from the hub's copy.
func (u *upsert) object(it *tracker.Item, old *tracker.Obj) *tracker.Obj {
	o := &tracker.Obj{UID: it.UID, Kind: it.Kind, Origin: store.OriginCentral, SyncState: store.SyncSynced,
		OwnerOrgUnit: u.facility}
	program, stage := tracker.Str(it.Data, "program"), tracker.Str(it.Data, "programStage")
	if old != nil {
		o.Slot = old.Slot
		program, stage = cmp.Or(program, old.Program), cmp.Or(stage, old.Stage)
	}
	switch it.Kind {
	case store.KindTrackedEntity:
		o.TET = tracker.Str(it.Data, "trackedEntityType")
	case store.KindEnrollment:
		o.TE, o.Program = it.TE, program
	case store.KindEvent:
		o.TE, o.Enrollment = it.TE, it.Enrollment
		o.Program, o.Stage = program, stage
		if o.TE == "" {
			if e := cmp.Or(u.batch[o.Enrollment], u.known[o.Enrollment]); e != nil {
				o.TE = e.TE
			}
		}
	}
	return o
}

// ofFacility reports whether the hub stores the object: central scoped a pull to the
// facility already, and what a manager discarded is the facility's; of an online read
// or save, only what the facility owns.
func (u *upsert) ofFacility(it *tracker.Item, o *tracker.Obj) bool {
	if it.Kind == store.KindEvent && u.stubbed[it.Enrollment] {
		return false // under an enrollment kept as a stub (tracker retention)
	}
	if u.a.From == Pulled || u.a.From == Discarded {
		return true
	}
	here := tracker.Str(it.Data, "orgUnit") == u.facility
	switch it.Kind {
	case store.KindTrackedEntity:
		owners := it.Data["programOwners"]
		if held := u.known[it.UID]; u.a.From == Saved && held != nil {
			owners = held.Data["programOwners"] // a save names none (tracker.StripHubOwned)
		}
		return here || slices.ContainsFunc(listOf(owners),
			func(po tracker.M) bool { return tracker.Str(po, "orgUnit") == u.facility })
	case store.KindEnrollment:
		owner := u.ownerOf(it.TE, o.Program)
		if owner == u.facility || (owner == "" && (here || u.owned(it.TE))) {
			return true
		}
		u.skipped[it.UID] = true
		return false
	case store.KindEvent:
		// A tracker event is the facility's when its enrollment is: one at this
		// facility of a person owned elsewhere (a referral, an event opened by
		// breaking the glass) is central's to show, online only. An event program's
		// event is the facility's when it is at the facility.
		if e := u.known[it.Enrollment]; u.skipped[it.Enrollment] || (e != nil && e.OwnerOrgUnit != u.facility) {
			return false
		}
		cat := u.h.Catalog()
		eventProgram := cat != nil && cat.Programs[o.Program] != nil && cat.Programs[o.Program].Event
		return u.owned(it.Enrollment) || (eventProgram && here)
	case store.KindRelationship:
		return u.owned(it.From.UID) || u.owned(it.To.UID)
	}
	return true
}

// keepsHubCopy reports whether the hub's copy stays, whatever central's says.
func (u *upsert) keepsHubCopy(it *tracker.Item, old *tracker.Obj) bool {
	switch old.SyncState {
	case store.SyncPending:
		return true // until pushed
	case store.SyncRejected:
		// The refused copy an answer replaces is named in it (Saved, Discarded).
		return !u.a.Objects[old.UID] && !u.h.Refusals.Supersedes(old.UID, it.Data)
	case store.SyncSynced:
		// A tombstone stays as the hub dated it: a deletion on central cannot be
		// undone, and a refusal closed on it (closeMoot, a discard) dates it the
		// hub's now, so Android's next download marks the record deleted. Central's
		// time of the deletion may be older than Android's last download from the
		// hub, which then never marked it (the GitHub Windows runner, 23 November
		// 2026, TestMootRefusalClosesItself).
		return old.Deleted && it.Data["deleted"] == true
	}
	return false
}

// followRefusal marks a copy whose refusal stays open: central's version changed after
// the refusal, so the hub's copy follows it, and the refusal is superseded until a hub
// manager resends or discards it (review R-22).
func (u *upsert) followRefusal(o, old *tracker.Obj) {
	refused := old.SyncState == store.SyncRejected && !u.a.Objects[old.UID]
	if old.SyncState == store.SyncSuperseded || refused {
		o.SyncState = store.SyncSuperseded
	}
	if refused {
		u.supersede = append(u.supersede, old.UID)
	}
}

// merge sets o's data to the hub's copy with central's version on top; false when that
// says nothing new.
func (u *upsert) merge(o *tracker.Obj, it *tracker.Item, old *tracker.Obj) bool {
	if old.Stub || it.Data["hubStub"] == true || old.SyncState == store.SyncRejected {
		// A stub never merges: merging would keep the old fields or the stub mark.
		// Nor does central's version of a refused object: the local data is what
		// central refused. A save holds only what the client sent: the rest of what
		// central has stays, or the record would lack it until the next pull.
		o.Data = u.answer(nil, it)
		if u.a.From == Saved && !old.Stub && it.Data["hubStub"] != true {
			o.Data = tracker.Merge(u.h.Refusals.WithoutRefused(old.UID, u.h.Index.Full(old)), it.Data)
		}
		return true
	}
	full := u.fulls[old.UID]
	if full == nil {
		full = u.h.Index.Full(old)
	}
	answer := u.answer(full, it)
	o.Data = tracker.Merge(full, answer)
	if u.a.From != Saved {
		u.h.dropCleared(o.Data, answer, it, u.a)
	}
	if owners, ok := answer["programOwners"].([]any); ok {
		o.Data["programOwners"] = u.mergeOwners(full["programOwners"], owners)
	}
	// Nothing new leaves only the user's visibility to store. Rewriting every object of
	// every online read wrote about 250 MB a minute on the Pis (docs/PERFORMANCE.md,
	// History, 2026-10-27).
	return old.SyncState != o.SyncState || old.OwnerOrgUnit != o.OwnerOrgUnit || !reflect.DeepEqual(o.Data, full)
}

// answer is what the answer says of an object whose copy the hub holds as held (nil for
// none): for an online read, without what its fields list left half told (widen).
func (u *upsert) answer(held tracker.M, it *tracker.Item) tracker.M {
	if u.a.From != Read {
		return it.Data
	}
	return widen(held, it.Data)
}

// mergeOwners is the hub's list of a person's program owners with the answer's on top.
// Central lists only the programs the reader may read, and of those only the one asked
// for (DHIS2-22370), so a program that is missing keeps its owner, unless it is the one
// asked for (review O-02).
func (u *upsert) mergeOwners(held any, answer []any) []any {
	said := map[string]tracker.M{}
	for _, po := range listOf(answer) {
		said[tracker.Str(po, "program")] = po
	}
	out := []any{}
	for _, po := range listOf(held) { // in their places: a pull of each program rewrites nothing
		program := tracker.Str(po, "program")
		if now, ok := said[program]; ok {
			out = append(out, now)
			delete(said, program)
		} else if program != u.a.Program {
			out = append(out, po)
		}
	}
	for _, po := range listOf(answer) {
		if _, ok := said[tracker.Str(po, "program")]; ok {
			out = append(out, po)
		}
	}
	return out
}

// itemFields: an object's lists, with the fields that name an item and hold its value.
var itemFields = map[string][2]string{"attributes": {"attribute", "value"}, "dataValues": {"dataElement", "value"},
	"notes": {"note", "value"}, "programOwners": {"program", "orgUnit"}}

// nestedFields: an object's nested objects that are of no use without a field.
var nestedFields = map[string]string{"geometry": "coordinates", "assignedUser": "uid"}

// widen returns central's answer to an online read without what its fields list left
// half told ("dataValues[dataElement]", "attributes::size", "geometry[type]"), so that
// one user's narrow read does not become every user's copy (review O-37). A list that
// does not name its items is left out, as one the read did not ask for. An item without
// its value, or a nested object without the field it needs (nestedFields), is the held
// one whatever else it says, or left out when the hub holds none; so is one that adds
// nothing to the held one. An item whose value is null was told: it has none.
func widen(held, answer tracker.M) tracker.M {
	out := maps.Clone(answer)
	for k, v := range answer {
		fields, isList := itemFields[k]
		if !isList {
			m, nested := v.(tracker.M)
			need, half := nestedFields[k]
			half = half && m[need] == nil
			if nested && (half || addsNothing(held[k], v)) {
				if out[k] = held[k]; out[k] == nil {
					delete(out, k)
				}
			}
			continue
		}
		if items, ok := widenItems(held[k], v, fields[0], fields[1]); ok {
			out[k] = items
		} else {
			delete(out, k)
		}
	}
	return out
}

// widenItems is widen for a list; ok is false when it does not name its items.
func widenItems(held, answer any, name, value string) (out []any, ok bool) {
	items, ok := answer.([]any)
	if !ok {
		return nil, false
	}
	have := map[string]tracker.M{}
	for _, m := range listOf(held) {
		have[tracker.Str(m, name)] = m
	}
	out = []any{}
	for _, v := range items {
		m, _ := v.(tracker.M)
		uid := tracker.Str(m, name)
		if uid == "" {
			return nil, false
		}
		_, told := m[value]
		switch old := have[uid]; {
		case old != nil && (!told || addsNothing(old, m)):
			out = append(out, old)
		case m[value] != nil:
			out = append(out, m)
		}
	}
	return out, true
}

// addsNothing reports whether answer holds nothing that differs from held: the same
// value, or an object with fewer fields.
func addsNothing(held, answer any) bool {
	h, isObject := held.(tracker.M)
	a, _ := answer.(tracker.M)
	if !isObject || a == nil {
		return reflect.DeepEqual(held, answer)
	}
	for k, v := range a {
		if !addsNothing(h[k], v) {
			return false
		}
	}
	return true
}

// stampTimes gives an object without times (an online read with a narrow fields list; a
// new object saved online has no createdAt, StoreCentral gives its updatedAt) the
// hub's now, so the hub's copy carries a time until the next pull gives central's, and
// a full pull running meanwhile keeps the object visible to its author (S2).
func (u *upsert) stampTimes(o *tracker.Obj) {
	o.UpdatedAt = tracker.Str(o.Data, "updatedAt")
	if o.UpdatedAt != "" && o.Data["createdAt"] != nil {
		return
	}
	now := u.h.CentralTime(time.Now())
	if o.UpdatedAt == "" {
		o.UpdatedAt, o.Data["updatedAt"] = now, now
	}
	if o.Data["createdAt"] == nil {
		o.Data["createdAt"] = now
	}
}

// write stores what take decided and the user's visibility of it, in one transaction.
func (u *upsert) write(userID int64) error {
	h := u.h
	changes := map[uint32]bool{}
	for _, o := range u.objs {
		if o.Slot == 0 {
			o.Slot = h.Index.SlotFor(o.UID)
		}
		changes[o.Slot] = true
	}
	vc := h.Index.PrepareVisibility(userID, changes)
	err := h.Store.Tx(context.Background(), func(tx *sql.Tx) error {
		for _, o := range u.objs {
			if o.Kind == visibilityOnly {
				continue
			}
			// A local save stored since the read above wins until pushed (review R-33).
			if pending, err := h.Store.Pending(tx, o.UID); err != nil {
				return err
			} else if pending {
				o.Kind = visibilityOnly
				continue
			}
			if err := h.Store.PutObject(tx, o.ToStore()); err != nil {
				return err
			}
		}
		for _, uid := range u.supersede {
			if u.batch[uid].Kind != visibilityOnly {
				if err := h.Refusals.ReportAgain(tx, uid); err != nil {
					return err
				}
			}
		}
		return vc.Write(h.Store, tx)
	})
	vc.Done(err == nil)
	return err
}

func listOf(v any) []tracker.M {
	arr, _ := v.([]any)
	var out []tracker.M
	for _, x := range arr {
		if m, ok := x.(tracker.M); ok {
			out = append(out, m)
		}
	}
	return out
}

// ImportOffline validates payload with im and writes what it accepts, with one outbox
// entry (spec 10.2 steps 3-4), as one offline tracker write (writeTracker). params are
// the client's import flags to send along on push (store.OutboxEntry.Params). It
// returns ErrUpgrading while an upgrade copies the store.
func (h *Hub) ImportOffline(userID int64, im *tracker.Importer, payload tracker.M, params string) (*tracker.ImportOutcome, int64, error) {
	var out *tracker.ImportOutcome
	var seq int64
	err := h.writeTracker(func() (err error) {
		out = im.Import(payload)
		seq, err = h.persistImport(userID, out, params)
		return err
	})
	return out, seq, err
}

// GoesAfter returns the latest pending save before the entry seq that the objects items
// have to go after, 0 for none: one that holds one of them, or a parent of one (review
// O-11), or values of the same person, whose attributes a save holds under the person or
// under any of their enrollments.
func (h *Hub) GoesAfter(items []*tracker.Item, seq int64) int64 {
	var need []string
	var after int64
	for _, it := range items {
		need = append(append(need, it.UID), refusal.Parents(it)...)
		if !holdsAttributes(it) {
			continue
		}
		te := h.personOf(it)
		need = append(need, te)
		for _, enr := range h.Index.EnrollmentsOf(te) {
			seqs, err := h.Store.EarlierPendingSeqsFor(seq, enr.UID)
			if err != nil {
				slog.Warn("looking for earlier saves of a person", "err", err)
			}
			for _, s := range seqs {
				if s > after && h.savesAttributes(s, enr.UID) {
					after = s
				}
			}
		}
	}
	return max(after, h.Store.EarlierPendingSeqFor(seq, need))
}

// personOf is the person whose attributes it holds: itself, or an enrollment's, which an
// update may leave out.
func (h *Hub) personOf(it *tracker.Item) string {
	if it.Kind != store.KindEnrollment {
		return it.UID
	}
	if o := h.Index.Get(it.UID); it.TE == "" && o != nil {
		return o.TE
	}
	return it.TE
}

// holdsAttributes reports whether a save of it sets attributes of a person.
func holdsAttributes(it *tracker.Item) bool {
	attrs, _ := it.Data["attributes"].([]any)
	return len(attrs) > 0
}

// savesAttributes reports whether the entry seq holds attributes under the enrollment
// uid; one that cannot be read may, and is refused at its turn.
func (h *Hub) savesAttributes(seq int64, uid string) bool {
	b, err := h.Store.OutboxPayload(seq)
	var p tracker.M
	if err != nil || json.Unmarshal(b, &p) != nil {
		return true
	}
	return slices.ContainsFunc(tracker.Flatten(p), func(it *tracker.Item) bool { return it.UID == uid && holdsAttributes(it) })
}

// persistImport writes the accepted objects and the outbox entry. The entry depends on
// the latest pending entry that holds any object it references or updates (GoesAfter).
func (h *Hub) persistImport(userID int64, out *tracker.ImportOutcome, params string) (int64, error) {
	if len(out.Accepted) == 0 {
		return 0, nil
	}
	payload, err := json.Marshal(out.Flat)
	if err != nil {
		return 0, err
	}
	after := h.GoesAfter(tracker.Flatten(out.Flat), store.SavedOnline)
	var seq int64
	err = h.Store.Tx(context.Background(), func(tx *sql.Tx) error {
		for _, o := range out.Accepted {
			if o.Slot == 0 {
				o.Slot = h.Index.SlotFor(o.UID)
			}
			if err := h.Store.PutObject(tx, o.ToStore()); err != nil {
				return err
			}
		}
		if seq, err = h.Store.AppendOutbox(tx, userID, payload, params, out.Refs, after); err != nil {
			return err
		}
		return h.Store.AddOutboxBases(tx, seq, out.Bases, out.Refs) // the overwrite count (sync/overwrites.go)
	})
	if err != nil {
		return 0, err
	}
	for _, o := range out.Accepted {
		h.Index.Put(o)
	}
	return seq, nil
}

// RestoreSaves puts back the saves copied to the USB stick, as pending, with the hub's
// copies of what they created here, so that staff see it before the push and a refusal
// finds it; a copy is refused where the save was refused before. An edit of a record
// central has gets no copy: the save holds only the fields the client sent, and a copy of
// those alone would hide the rest of the record until the push. The pull brings that
// record, and the push sends the edit whatever copy the hub holds by then
// (sync.pushEntry). It returns the saves put back.
//
// It runs before Unlock reads the runtime, which ImportState has just put back.
func (h *Hub) RestoreSaves(entries []*store.RawOutbox) (int, error) {
	rt := &Runtime{}
	if b, err := h.Store.State("runtime"); err != nil {
		return 0, err
	} else if err := json.Unmarshal(b, rt); b != nil && err != nil {
		return 0, err
	}
	if rt.Catalog != nil {
		rt.Catalog.Index()
	}
	copies := map[string]*tracker.Obj{}
	var objs []*tracker.Obj
	for _, e := range entries {
		if e.Kind != store.OutboxTracker || rt.Catalog == nil {
			continue
		}
		b, err := h.Store.OpenOutboxPayload(e.Seq, e.PayloadEnc)
		var payload tracker.M
		if err != nil || json.Unmarshal(b, &payload) != nil {
			continue // the push refuses it as damaged
		}
		im := &tracker.Importer{Ix: h.Index, V: &tracker.Viewer{Facility: rt.Facility, Catalog: rt.Catalog}, DefaultAOC: rt.DefaultAOC}
		im.Now = store.ParseTime(e.CreatedAt).In(h.centralZone())
		if u, _ := h.Store.UserByID(e.UserID); u != nil {
			im.Username, im.UserUID = u.Username, u.UserUID
		}
		for _, it := range tracker.Flatten(payload) {
			old, refused := copies[it.UID], false
			if !slices.ContainsFunc(e.Objects, func(r store.OutboxRef) bool {
				refused = refused || r.UID == it.UID && r.State == store.ObjectRefused
				return r.UID == it.UID && r.State != store.ObjectDone && (r.Created || old != nil)
			}) {
				continue
			}
			o := im.Restore(it, old, func(uid string) *tracker.Obj { return copies[uid] })
			if o == nil {
				continue
			}
			if refused && (old == nil || old.SyncState == store.SyncRejected) {
				o.SyncState = store.SyncRejected // no save of it waits
			}
			if o.Slot == 0 {
				o.Slot = h.Index.SlotFor(o.UID)
			}
			if old == nil {
				objs = append(objs, o)
			} else {
				objs[slices.Index(objs, old)] = o
			}
			copies[it.UID] = o
		}
	}
	stored := make([]*store.Object, len(objs))
	for i, o := range objs {
		stored[i] = o.ToStore()
	}
	return h.Store.RestoreOutbox(entries, stored)
}

// RemoveVisibilityExcept drops userID from central-origin objects of the given
// programs ("" for objects without one) that a full pull did not list (spec 11.3). It
// starts from the user's bitmap in memory, so only the objects it may remove are
// read: scanning the store for each user's full pull read the whole data file.
// Objects updated after since (the listing's start, in central's time) stay visible:
// the hub wrote or passed them on to central after the listing began, so their
// absence from the listing says nothing about what central shows now (S2).
func (h *Hub) RemoveVisibilityExcept(userID int64, programs []string, seen map[uint32]bool, since string) int {
	var cands []int64
	for _, slot := range h.Index.VisibleSlots(userID) {
		if !seen[slot] {
			cands = append(cands, int64(slot))
		}
	}
	if len(cands) == 0 {
		return 0
	}
	objs, err := h.Store.SlotOrigins(cands)
	if err != nil {
		slog.Warn("removing visibility", "user", userID, "err", err)
		return 0
	}
	changes := map[uint32]bool{}
	for slot, o := range objs {
		if o.Origin != store.OriginCentral || !slices.Contains(programs, o.Program) {
			continue
		}
		if since != "" && o.UpdatedAt > since {
			continue // written or passed on to central after the listing started (S2)
		}
		changes[uint32(slot)] = false
	}
	if len(changes) == 0 {
		return 0
	}
	if err := h.setVisibility(userID, changes); err != nil {
		slog.Warn("removing visibility", "user", userID, "err", err)
		return 0
	}
	return len(changes)
}

// MarkVisible records that central showed objects already held to the user (the
// ID-list pull, spec 11.3), by their slots.
func (h *Hub) MarkVisible(userID int64, slots []uint32) error {
	changes := map[uint32]bool{}
	for _, s := range slots {
		if s != 0 && !h.Index.VisibleTo(&tracker.Obj{Slot: s}, userID) {
			changes[s] = true
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return h.setVisibility(userID, changes)
}

// dropCleared removes from data (the hub's copy merged with central's answer) the
// values central no longer holds: the data values an event's answer leaves out, and
// the attributes a person's or an enrollment's answer covers but leaves out
// (StoreCentral). A list the answer leaves out altogether is kept: the request did not
// ask for it.
func (h *Hub) dropCleared(data, answer tracker.M, it *tracker.Item, a Answer) {
	switch it.Kind {
	case store.KindEvent:
		if dv, ok := answer["dataValues"]; ok {
			data["dataValues"] = dv
		}
	case store.KindTrackedEntity:
		dropAttributes(data, answer, func() map[string]bool {
			return h.coveredAttributes(cmp.Or(tracker.Str(answer, "trackedEntityType"), tracker.Str(data, "trackedEntityType")), a.Program)
		})
	case store.KindEnrollment:
		// Central lists the program's attributes on each enrollment (checked on 2.42.7.1).
		dropAttributes(data, answer, func() map[string]bool {
			return h.coveredAttributes("", tracker.Str(data, "program"))
		})
	}
}

// dropAttributes removes from data the attributes in covered that answer leaves out,
// when answer holds attributes at all.
func dropAttributes(data, answer tracker.M, covered func() map[string]bool) {
	incoming, ok := answer["attributes"].([]any)
	if !ok {
		return
	}
	cov := covered()
	sent := map[string]bool{}
	for _, v := range incoming {
		if m, ok := v.(tracker.M); ok {
			sent[tracker.Str(m, "attribute")] = true
		}
	}
	merged, _ := data["attributes"].([]any)
	data["attributes"] = slices.DeleteFunc(slices.Clone(merged), func(v any) bool {
		m, _ := v.(tracker.M)
		id := tracker.Str(m, "attribute")
		return cov[id] && !sent[id]
	})
}

// coveredAttributes are the attributes an answer covers: those of the program the
// request named, or without one those of the person's type (tet). Without a program
// central leaves out the attributes of the programs the person is enrolled in (2.43),
// so their absence says nothing: taking them for cleared removed the person from
// offline searches (review O-17).
func (h *Hub) coveredAttributes(tet, program string) map[string]bool {
	out := map[string]bool{}
	cat := h.Catalog()
	if cat == nil {
		return out
	}
	attrs := cat.TETAttributes[tet]
	if p := cat.Programs[program]; p != nil {
		attrs = p.Attributes
	}
	for _, at := range attrs {
		out[at.ID] = true
	}
	return out
}

// RecordScopes notes that these tracked entities (uid -> their updatedAt in central's
// answer) were fetched in full for scope.
func (h *Hub) RecordScopes(tes map[string]string, scope string) error {
	err := h.Store.Tx(context.Background(), func(tx *sql.Tx) error {
		for te, upd := range tes {
			if err := h.Store.AddTEScope(tx, te, scope, upd); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		h.Index.AddScopes(tes, scope)
	}
	return err
}

// setVisibility stores and applies one user's visibility changes.
func (h *Hub) setVisibility(userID int64, changes map[uint32]bool) error {
	return h.setVisibilities(map[int64]map[uint32]bool{userID: changes})
}

// setVisibilities stores and applies several users' visibility changes in one
// transaction.
func (h *Hub) setVisibilities(changes map[int64]map[uint32]bool) error {
	cs := h.Index.PrepareVisibilities(changes)
	err := h.Store.Tx(context.Background(), func(tx *sql.Tx) error { return cs.Write(h.Store, tx) })
	cs.Done(err == nil)
	return err
}

// ShareByRules adds every user who may read an object under the local-object rules
// (spec 8.2) to its visibility set. Used for objects the hub learns from online
// writes, so other users see them offline before their own next pull.
func (h *Hub) ShareByRules(uids []string) {
	users, err := h.Store.Users()
	if err != nil {
		return
	}
	all := map[int64]map[uint32]bool{}
	for _, u := range users {
		v := h.Viewer(u.ID)
		if !v.Access.InFacility(h.FacilityPath()) {
			continue
		}
		changes := map[uint32]bool{}
		for _, uid := range uids {
			o := h.Index.Get(uid)
			if o == nil || o.Slot == 0 || h.Index.VisibleTo(o, u.ID) {
				continue
			}
			probe := *o
			probe.Origin = store.OriginLocal
			if h.Index.CanRead(v, &probe) {
				changes[o.Slot] = true
			}
		}
		if len(changes) > 0 {
			all[u.ID] = changes
		}
	}
	if len(all) > 0 {
		if err := h.setVisibilities(all); err != nil {
			slog.Warn("sharing by rules", "users", len(all), "err", err)
		}
	}
}

// ApplyTransfer records that the facility no longer owns the tracked entity in the
// program (a transfer out, through the hub or found by the ownership check): the
// enrollments and their events are marked as owned by owner ("" when unknown), which
// hides them from everyone offline, and every user's visibility of them is cleared.
func (h *Hub) ApplyTransfer(teUID, program, owner string) error {
	if owner == h.Facility() {
		return nil // a transfer in: the ownership check brings it back (sync.checkOwnership)
	}
	var objs []*tracker.Obj
	if te := h.Index.Get(teUID); te != nil && owner != "" {
		objs = append(objs, te.WithData(tracker.SetProgramOwner(h.Index.Full(te), teUID, program, owner)))
	}
	slots := map[uint32]bool{}
	for _, e := range h.Index.EnrollmentsOf(teUID) {
		if e.Program != program {
			continue
		}
		related := append([]*tracker.Obj{e}, h.Index.EventsOf(e.UID)...)
		for _, x := range related {
			n := x.WithData(h.Index.Full(x))
			n.OwnerOrgUnit = owner
			objs = append(objs, n)
			slots[x.Slot] = false
		}
	}
	err := h.Store.Tx(context.Background(), func(tx *sql.Tx) error {
		for _, o := range objs {
			if err := h.Store.PutObject(tx, o.ToStore()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, o := range objs {
		h.Index.Put(o)
	}
	users, err := h.Store.Users()
	if err != nil {
		return err
	}
	all := map[int64]map[uint32]bool{}
	for _, u := range users {
		all[u.ID] = slots
	}
	if err := h.setVisibilities(all); err != nil {
		return err
	}
	slog.Info("ownership moved away", "trackedEntity", teUID, "program", program, "owner", owner, "objects", len(objs))
	return nil
}

// stubOld replaces, among items central returned, each closed enrollment whose last
// change is before its program's retention cut-off by its stub (tracker retention),
// and returns those it replaced: their events are not stored. Central sends them with
// a person fetched for another reason, or to an online read. An enrollment something
// unsynced refers to (an offline edit of one of its events, a relationship) is kept in
// full until that is pushed.
func (h *Hub) stubOld(items []*tracker.Item, get func(string) *tracker.Obj) map[string]bool {
	out := map[string]bool{}
	cat, ret, now := h.Catalog(), h.Retention(), h.CentralNow()
	if cat == nil {
		return out
	}
	for _, it := range items {
		program := tracker.Str(it.Data, "program")
		if it.Kind != store.KindEnrollment || it.Data["hubStub"] == true || cat.Programs[program] == nil ||
			cat.Programs[program].Event || tracker.Str(it.Data, "status") == "ACTIVE" {
			continue
		}
		cutoff, ok := ret.Cutoff(program, now)
		// No time (a narrow fields list) is no reason to stub.
		upd := tracker.Str(it.Data, "updatedAt")
		if !ok || upd == "" || upd >= cutoff || h.referenced(it.UID, get) {
			continue
		}
		it.Data = tracker.StubOf(it.Data)
		out[it.UID] = true
	}
	return out
}

// referenced reports whether something unsynced refers to a stored enrollment: the
// enrollment itself, an event under it, or a relationship with it.
func (h *Hub) referenced(uid string, get func(string) *tracker.Obj) bool {
	if o := get(uid); o != nil && o.SyncState != store.SyncSynced {
		return true
	}
	for _, o := range slices.Concat(h.Index.EventsOf(uid), h.Index.RelationshipsOf(uid)) {
		if o.SyncState != store.SyncSynced {
			return true
		}
	}
	return false
}
