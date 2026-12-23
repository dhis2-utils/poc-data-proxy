package tracker

import (
	"context"
	"encoding/json"
	"log/slog"
	"math/bits"
	"slices"
	"sync"

	"github.com/dhis2/facility-hub/internal/access"
	"github.com/dhis2/facility-hub/internal/store"
)

// Index answers questions about the hub's tracker objects (spec 9.3). The objects
// live only in the store's data file: queries read its indexed columns and each
// object's slim JSON (slim.go), and rendering reads full payloads. An in-memory copy of
// every object took about 2 KB each, beyond a Pi at a busy facility's size
// (docs/PERFORMANCE.md, "How the hub scales"). What stays in memory is small:
// the visibility bitmaps and the pull scopes.
//
// Objects handed out are immutable: writers store a new version and call Put.
type Index struct {
	mu    sync.RWMutex
	vis   map[int64]bitmap // user -> visible central-origin slots (visibility.go)
	visMu sync.Mutex       // one visibility change at a time, taken before any transaction
	// slotMu guards nextSlot and pending: handing out a slot looks the object up in
	// the store, and readers of the bitmaps (ix.mu) should not wait on that.
	slotMu   sync.Mutex
	nextSlot uint32                     // last slot handed out
	pending  map[string]uint32          // slots handed out to objects not yet stored
	scopes   map[string][]store.TEScope // tracked entity -> pull scopes fetched in full (store.TEScopes)
	store    *store.Store
	payloads payloadCache  // decoded payloads, by version (payloads.go)
	pages    pagePositions // where each user's last page of a query ended (pagepos.go)
}

// NewStoreIndex is the index of a hub's store.
func NewStoreIndex(s *store.Store) *Index {
	return &Index{vis: map[int64]bitmap{}, pending: map[string]uint32{}, scopes: map[string][]store.TEScope{}, store: s}
}

// Scopes returns the pull scopes the tracked entity was fetched in full for.
func (ix *Index) Scopes(te string) []store.TEScope {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return slices.Clone(ix.scopes[te])
}

// AddScopes records that these tracked entities (uid -> updatedAt in the answer) were
// fetched in full for scope.
func (ix *Index) AddScopes(tes map[string]string, scope string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for te, upd := range tes {
		i := slices.IndexFunc(ix.scopes[te], func(s store.TEScope) bool { return s.Scope == scope })
		if i < 0 {
			ix.scopes[te] = append(ix.scopes[te], store.TEScope{Scope: scope, UpdatedAt: upd})
		} else {
			ix.scopes[te][i].UpdatedAt = upd
		}
	}
}

// Load reads what the index keeps in memory from the store, which must be unlocked.
func (ix *Index) Load(s *store.Store) error {
	chunks, err := s.VisibilityChunks()
	if err != nil {
		return err
	}
	scopes, err := s.TEScopes()
	if err != nil {
		return err
	}
	vis := map[int64]bitmap{}
	for user, c := range chunks {
		vis[user] = bitmapFromChunks(c)
	}
	ix.visMu.Lock()
	ix.slotMu.Lock()
	ix.mu.Lock()
	ix.vis, ix.pending, ix.scopes, ix.store = vis, map[string]uint32{}, scopes, s
	ix.nextSlot = uint32(s.MaxSlot())
	ix.mu.Unlock()
	ix.slotMu.Unlock()
	ix.visMu.Unlock()
	ix.payloads.clear()
	ix.pages.clear()
	return nil
}

// Clear forgets what the index holds in memory (on lock or reset).
func (ix *Index) Clear() {
	ix.visMu.Lock()
	ix.slotMu.Lock()
	ix.mu.Lock()
	ix.vis, ix.pending, ix.scopes = map[int64]bitmap{}, map[string]uint32{}, map[string][]store.TEScope{}
	ix.nextSlot = 0
	ix.mu.Unlock()
	ix.slotMu.Unlock()
	ix.visMu.Unlock()
	ix.payloads.clear()
	ix.pages.clear()
}

// FromStore converts a stored row: with its payload, a full object; without, the slim
// object its Slim column holds.
func FromStore(o *store.Object) (*Obj, error) {
	n := &Obj{UID: o.UID, Kind: o.Kind, TE: o.TE, Enrollment: o.Enrollment, Program: o.Program, Stage: o.Stage,
		TET: o.TET, OwnerOrgUnit: o.OwnerOrgUnit, UpdatedAt: o.UpdatedAt, Origin: o.Origin, SyncState: o.SyncState,
		Slot: uint32(o.Slot), Deleted: o.Deleted, Stub: o.Stub}
	raw := o.Payload
	if raw == nil {
		raw, n.slim = o.Slim, true
	}
	if len(raw) == 0 {
		n.Data = M{}
		return n, nil
	}
	if err := json.Unmarshal(raw, &n.Data); err != nil {
		return nil, err
	}
	return n, nil
}

func (o *Obj) ToStore() *store.Object {
	if o.slim {
		panic("tracker: storing the slim copy of " + o.UID + " would lose its payload; use Index.Full")
	}
	b, _ := json.Marshal(o.Data)
	slim, _ := json.Marshal(slimmed(o).Data)
	so := &store.Object{UID: o.UID, Kind: o.Kind, TE: o.TE, Enrollment: o.Enrollment, Program: o.Program,
		Stage: o.Stage, TET: o.TET, OwnerOrgUnit: o.OwnerOrgUnit, UpdatedAt: o.UpdatedAt, Origin: o.Origin,
		SyncState: o.SyncState, Payload: b, Slot: int64(o.Slot), Slim: slim,
		CreatedAt: Str(o.Data, "createdAt"), Status: Str(o.Data, "status")}
	switch o.Kind {
	case store.KindTrackedEntity:
		for _, a := range list(o.Data, "attributes") {
			// A cleared attribute has no row, as on central: filters and the unique
			// check took the text "<nil>" for its value.
			if val := valueText(a["value"]); val != "" {
				so.Attrs = append(so.Attrs, store.Attr{Attr: Str(a, "attribute"), Value: val})
			}
		}
	case store.KindRelationship:
		so.RelFrom, so.RelTo = RelRef(asM(o.Data["from"])).UID, RelRef(asM(o.Data["to"])).UID
	}
	return so
}

// Put records that o was stored: the slot handed out for it is no longer pending.
func (ix *Index) Put(o *Obj) {
	ix.slotMu.Lock()
	defer ix.slotMu.Unlock()
	delete(ix.pending, o.UID)
}

// objects runs a query over the objects table whose columns are store.ObjectCols("").
func (ix *Index) objects(query string, args ...any) []*Obj {
	if ix.store == nil || !ix.store.Unlocked() {
		return nil
	}
	rows, err := ix.store.QueryObjects(query, args...)
	if err != nil {
		slog.Warn("index query", "err", err)
		return nil
	}
	out := make([]*Obj, 0, len(rows))
	for _, r := range rows {
		if o, err := FromStore(r); err == nil {
			out = append(out, o)
		}
	}
	return out
}

func (ix *Index) Get(uid string) *Obj {
	if uid == "" {
		return nil
	}
	if objs := ix.objects(`SELECT `+store.ObjectCols("")+` FROM objects WHERE uid = ?`, uid); len(objs) == 1 {
		return objs[0]
	}
	return nil
}

// GetMany returns these objects by uid (missing ones are left out).
func (ix *Index) GetMany(uids []string) map[string]*Obj {
	out := map[string]*Obj{}
	if ix.store == nil || !ix.store.Unlocked() || len(uids) == 0 {
		return out
	}
	rows, err := ix.store.ObjectsByUID(uids)
	if err != nil {
		slog.Warn("index query", "err", err)
		return out
	}
	for uid, r := range rows {
		if o, err := FromStore(r); err == nil {
			out[uid] = o
		}
	}
	return out
}

func (ix *Index) EnrollmentsOf(te string) []*Obj {
	return ix.objects(`SELECT `+store.ObjectCols("")+` FROM objects WHERE te_uid = ? AND kind = 'enrollment'`, te)
}

func (ix *Index) EventsOf(enrollment string) []*Obj {
	return ix.objects(`SELECT `+store.ObjectCols("")+` FROM objects WHERE enrollment_uid = ? AND kind = 'event'`, enrollment)
}

func (ix *Index) EventsOfTE(te string) []*Obj {
	return ix.objects(`SELECT `+store.ObjectCols("")+` FROM objects WHERE te_uid = ? AND kind = 'event'`, te)
}

func (ix *Index) RelationshipsOf(uid string) []*Obj {
	// Only relationships have ends: no kind condition, so both end indexes serve.
	return ix.objects(`SELECT `+store.ObjectCols("")+` FROM objects WHERE rel_from = ? OR rel_to = ?`, uid, uid)
}

// The same lookups, kept for the rest of one request: rendering a page asks for the
// same children several times (prefetch, attributes, the children themselves).
func (ix *Index) enrollmentsFor(v *Viewer, te string) []*Obj {
	return v.memo("enr:"+te, func() []*Obj { return ix.EnrollmentsOf(te) })
}

func (ix *Index) eventsFor(v *Viewer, enrollment string) []*Obj {
	return v.memo("ev:"+enrollment, func() []*Obj { return ix.EventsOf(enrollment) })
}

func (ix *Index) relationshipsFor(v *Viewer, uid string) []*Obj {
	return v.memo("rel:"+uid, func() []*Obj { return ix.RelationshipsOf(uid) })
}

// Len is how many objects the hub holds.
func (ix *Index) Len() int {
	if ix.store == nil || !ix.store.Unlocked() {
		return 0
	}
	return ix.store.CountKind("")
}

// AttributeValueTaken reports whether a tracked entity other than te holds this value
// of the attribute (unique attributes, E1064).
func (ix *Index) AttributeValueTaken(attr, value, te string) bool {
	if ix.store == nil || !ix.store.Unlocked() {
		return false
	}
	var n int
	ix.store.DB().QueryRow(`SELECT count(*) FROM te_attrs WHERE attr = ? AND value = ? AND te_uid <> ?`, attr, value, te).Scan(&n)
	return n > 0
}

// EnrolledTEs returns the tracked entities with a synced enrollment in program owned by
// owner (the ownership check).
func (ix *Index) EnrolledTEs(program, owner string) []string {
	return ix.enrolledTEs(sqlEnrolledOwned, program, owner)
}

// EnrolledElsewhere returns the tracked entities with a synced enrollment in program
// owned by another org unit than owner, or by none known: people the hub still holds,
// hidden, after a transfer out (the ownership check, which shows them again if central
// lists them as owner's).
func (ix *Index) EnrolledElsewhere(program, owner string) []string {
	return ix.enrolledTEs(sqlEnrolledElsewhere, program, owner)
}

const (
	sqlEnrolledOwned = `SELECT DISTINCT te_uid FROM objects WHERE kind = 'enrollment' AND program = ?
 AND owner_org_unit = ? AND sync_state = ?`
	sqlEnrolledElsewhere = `SELECT DISTINCT te_uid FROM objects WHERE kind = 'enrollment' AND program = ?
 AND owner_org_unit <> ? AND sync_state = ?`
)

func (ix *Index) enrolledTEs(q, program, owner string) []string {
	if ix.store == nil || !ix.store.Unlocked() {
		return nil
	}
	rows, err := ix.store.DB().Query(q, program, owner, store.SyncSynced)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var te string
		if rows.Scan(&te) == nil {
			out = append(out, te)
		}
	}
	return out
}

// VisibleSlots returns the slots visible to the user, from the bitmap in memory.
func (ix *Index) VisibleSlots(userID int64) []uint32 {
	var out []uint32
	for w, word := range ix.bitmapOf(userID) {
		for word != 0 {
			out = append(out, uint32(w)*64+uint32(bits.TrailingZeros64(word)))
			word &= word - 1
		}
	}
	return out
}

// Viewer is the user a read or write is evaluated for.
type Viewer struct {
	// AccessibleAsFacility serves orgUnitMode ACCESSIBLE/CAPTURE searches from the
	// facility's data offline instead of refusing them (Capture search and uniqueness
	// checks use ACCESSIBLE; FINDINGS.md).
	AccessibleAsFacility bool
	// SearchScope: the facility is in the user's search scope. Central-origin objects
	// carry central's own decision per user; for local objects the hub decides, and
	// requires this as well as the program and stage rules (review M9).
	SearchScope bool
	UserID      int64
	Access      *access.List
	Facility    string
	Catalog     *access.Catalog
	// Major is central's DHIS2 major version (42, 43); search filters follow its rules
	// (filterKind). 0 when unknown: the newest rules.
	Major int
	// IncludeDeleted: the request asked for includeDeleted=true (Android's download),
	// so tombstones are read too, marked deleted. Otherwise they are not there.
	IncludeDeleted bool
	// Ctx is the request's: a search stops when its client has gone, so abandoned
	// searches do not pile up on a slow machine (docs/PERFORMANCE.md, "On a Windows PC").
	Ctx context.Context

	payloads map[string]M      // full payloads loaded for this request (prefetch)
	related  map[string][]*Obj // children looked up for this request (enrollmentsFor and the like)
}

// valueType is the value type of an attribute or data element, "" if the catalog
// does not say (one from before value types: filters then compare as text).
func (v *Viewer) valueType(uid string) string {
	if v.Catalog == nil {
		return ""
	}
	return v.Catalog.ValueTypes[uid]
}

// gone is the answer to a search whose client has gone (nginx's code: nobody reads it).
var gone = &APIError{Status: 499, Message: "client closed request"}

func (v *Viewer) ctx() context.Context {
	if v == nil || v.Ctx == nil {
		return context.Background()
	}
	return v.Ctx
}

func (v *Viewer) memo(key string, load func() []*Obj) []*Obj {
	if v == nil {
		return load()
	}
	if objs, ok := v.related[key]; ok {
		return objs
	}
	if v.related == nil {
		v.related = map[string][]*Obj{}
	}
	objs := load()
	v.related[key] = objs
	return objs
}

// accessAllows checks a central-origin object against the user's current access list:
// central decided visibility at the last pull, but access lost since (refreshed at
// each sync and login) hides the object at once, before the next full pull removes it.
func (ix *Index) accessAllows(v *Viewer, o *Obj) bool {
	switch o.Kind {
	case store.KindTrackedEntity:
		return o.TET == "" || v.Access.TET(o.TET).Read
	case store.KindEnrollment:
		return programReadable(v, o.Program)
	case store.KindEvent:
		return programReadable(v, o.Program) && v.Access.Stage(o.Stage).Read
	case store.KindRelationship:
		// Central shows a relationship only with read access to both ends.
		for _, side := range []string{"from", "to"} {
			for _, kind := range endKinds {
				if m := asM(asM(o.Data[side])[kind]); m != nil {
					if e := ix.endObj(kind, m); endKnown(e) && !ix.accessAllows(v, e) {
						return false
					}
				}
			}
		}
	}
	return true
}

// endKinds are the kinds of object a relationship's end can be, each under its name.
var endKinds = []string{store.KindTrackedEntity, store.KindEnrollment, store.KindEvent}

// endObj is the object m at a relationship's end, with the program, stage and type that
// decide who may read it: from m, or from the hub's own copy when m does not say (a
// client's save, or a read with a narrow fields list).
func (ix *Index) endObj(kind string, m M) *Obj {
	e := &Obj{UID: Str(m, kind), Kind: kind, TE: Str(m, "trackedEntity"), Program: Str(m, "program"),
		Stage: Str(m, "programStage"), TET: Str(m, "trackedEntityType")}
	if !endKnown(e) {
		if held := ix.Get(e.UID); held != nil && held.Kind == kind {
			return held
		}
	}
	return e
}

// endKnown reports whether e says what decides who may read it.
func endKnown(e *Obj) bool {
	switch e.Kind {
	case store.KindTrackedEntity:
		return e.TET != ""
	case store.KindEnrollment:
		return e.Program != ""
	}
	return e.Program != "" && e.Stage != ""
}

// programReadable: data read access to the program and, for a tracker program, to its
// tracked entity type. Without the latter central hides the program's enrollments and
// events (404 one by one, E1006 for lists; 2.42 and 2.43, checked live), as the pull
// does (sync.pullGroup).
func programReadable(v *Viewer, program string) bool {
	if !v.Access.Program(program).Read {
		return false
	}
	if v.Catalog != nil {
		if pm := v.Catalog.Programs[program]; pm != nil && pm.TET != "" {
			return v.Access.TET(pm.TET).Read
		}
	}
	return true
}

// CanRead applies spec 8.2.
func (ix *Index) CanRead(v *Viewer, o *Obj) bool {
	if o == nil || v.Access == nil || o.OwnerOrgUnit != v.Facility || (o.Deleted && !v.IncludeDeleted) || o.Stub {
		return false
	}
	if o.Origin == store.OriginCentral {
		return ix.accessAllows(v, o) && ix.VisibleTo(o, v.UserID)
	}
	if !v.SearchScope || !ix.optionsReadable(v, o) {
		return false
	}
	switch o.Kind {
	case store.KindTrackedEntity:
		return v.Access.TET(o.TET).Read
	case store.KindEnrollment:
		return programReadable(v, o.Program)
	case store.KindEvent:
		return programReadable(v, o.Program) && v.Access.Stage(o.Stage).Read
	case store.KindRelationship:
		// Each end must be of the kind its reference names, so never a relationship:
		// a stored relationship that pointed at itself recursed until the stack ran
		// out (review R-01).
		for _, ref := range []Ref{RelRef(asM(o.Data["from"])), RelRef(asM(o.Data["to"]))} {
			if end := ix.Get(ref.UID); end == nil || end.Kind != ref.Kind || !ix.CanRead(v, end) {
				return false
			}
		}
		return true
	}
	return false
}

// optionsReadable: an event or enrollment the hub holds under a non-default attribute
// option combination (written through the hub) is readable only with read access to
// each of its category options, as central decides. Central's own objects come with
// their visibility from the pull (listed per user for such programs).
func (ix *Index) optionsReadable(v *Viewer, o *Obj) bool {
	if (o.Kind != store.KindEvent && o.Kind != store.KindEnrollment) || v.Catalog == nil {
		return true
	}
	pm := v.Catalog.Programs[o.Program]
	if pm == nil || (o.Kind == store.KindEvent && !pm.AttributeCombo) ||
		(o.Kind == store.KindEnrollment && !pm.EnrollmentAttributeCombo) {
		return true
	}
	// Search rows carry their data encoded, or none when the query does not need it:
	// then read the object (only local objects of such programs come here).
	aoc := Str(withData(o).Data, "attributeOptionCombo")
	if aoc == "" && o.Data == nil && len(o.raw) == 0 {
		aoc = Str(ix.Full(o), "attributeOptionCombo")
	}
	if aoc == "" {
		return true
	}
	opts, ok := v.Catalog.AOCs[aoc]
	if !ok {
		return true // the default combination, or one of a program without a combination
	}
	return v.Access.MayReadOptions(opts)
}

// Forget drops the caches after objects were removed from the store (pruning).
func (ix *Index) Forget() {
	ix.payloads.clear()
	ix.pages.clear()
}
