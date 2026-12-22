package tracker

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/store"
)

// APIError is an error the hub returns in the target version's error format.
type APIError struct {
	Status  int
	Message string
	Code    string
	Param   string // set for unsupported parameters, so they can be logged (spec 10.1)
}

func (e *APIError) Error() string { return e.Message }

func NeedsConnection(msg string) *APIError {
	return &APIError{Status: 503, Message: "needs connection: " + msg}
}

func unsupported(p string) *APIError {
	return &APIError{Status: 400, Message: "not supported offline: " + p, Param: p}
}

func badRequest(format string, a ...any) *APIError {
	return &APIError{Status: 400, Message: fmt.Sprintf(format, a...)}
}

// Result is a page of rendered objects.
type Result struct {
	Collection string
	Items      []M
	Total      int
	Page       int
	PageSize   int
	Paging     bool
	TotalPages bool
}

// Parameters each collection accepts offline. Anything else returns 400 (spec 10.1).
var allowed = map[string][]string{
	"trackedEntities": {"orgUnits", "orgUnit", "orgUnitMode", "ouMode", "program", "trackedEntityType", "trackedEntity",
		"trackedEntities", "filter", "enrollmentStatus", "programStatus", "updatedAfter", "updatedBefore",
		"enrollmentEnrolledAfter", "enrollmentEnrolledBefore", "order", "page", "pageSize", "totalPages", "paging",
		"skipPaging", "fields", "includeDeleted"},
	"enrollments": {"orgUnits", "orgUnit", "orgUnitMode", "ouMode", "program", "trackedEntity", "enrollments",
		"status", "programStatus", "enrollmentStatus", "updatedAfter", "updatedBefore", "enrolledAfter",
		"enrolledBefore", "order", "page", "pageSize", "totalPages", "paging", "skipPaging", "fields", "includeDeleted"},
	"events": {"orgUnits", "orgUnit", "orgUnitMode", "ouMode", "program", "programStage", "trackedEntity",
		"enrollment", "enrollments", "events", "event", "filter", "filterAttributes", "status", "enrollmentStatus", "programStatus",
		"updatedAfter", "updatedBefore", "occurredAfter", "occurredBefore", "scheduledAfter", "scheduledBefore",
		"order", "page", "pageSize", "totalPages", "paging", "skipPaging", "fields", "includeDeleted"},
	"relationships": {"trackedEntity", "enrollment", "event", "order", "page", "pageSize", "totalPages", "paging",
		"skipPaging", "fields", "includeDeleted"},
	"single": {"fields", "program", "includeDeleted", "orgUnitMode", "ouMode"},
}

// orderable is what each collection can be ordered by, as central (2.42 and 2.43, the
// export mappers' ORDERABLE_FIELDS): these fields, and on people and events UIDs (of
// attributes and data elements).
var orderable = map[string]struct {
	fields []string
	uids   string
}{
	"trackedEntities": {[]string{"createdAt", "createdAtClient", "enrolledAt", "inactive", "trackedEntity", "updatedAt",
		"updatedAtClient"}, "attribute"},
	"enrollments": {[]string{"completedAt", "createdAt", "createdAtClient", "enrolledAt", "updatedAt", "updatedAtClient"}, ""},
	"events": {[]string{"assignedUser", "assignedUserDisplayName", "attributeOptionCombo", "completedAt", "completedBy",
		"createdAt", "createdAtClient", "createdBy", "deleted", "enrolledAt", "enrollment", "enrollmentStatus", "event",
		"followUp", "occurredAt", "orgUnit", "program", "programStage", "scheduledAt", "status", "storedBy",
		"trackedEntity", "updatedAt", "updatedAtClient", "updatedBy"}, "data element and attribute"},
	"relationships": {[]string{"createdAt", "createdAtClient"}, ""},
}

// valueOrder reports whether an order key names a data element or attribute: a UID
// that is not a field central orders by. "scheduledAt" and "completedAt" have a UID's
// shape (a letter and ten letters or digits) and were taken for data elements, so the
// order was ignored (the oracle on Sierra Leone 2.42, 17 November 2026).
func valueOrder(f string) bool { return ValidUID(f) && !orderFields[f] }

var orderFields = map[string]bool{}

func init() {
	for _, o := range orderable {
		for _, f := range o.fields {
			orderFields[f] = true
		}
	}
}

// checkOrder refuses an order central refuses (400, its texts), rather than ignoring
// it (review R-51).
func checkOrder(collection, order string) *APIError {
	o, ok := orderable[collection]
	if !ok {
		return nil
	}
	suffix := fmt.Sprintf("Supported fields are '%s'. All of which can at most be specified once.", strings.Join(o.fields, ", "))
	if o.uids != "" {
		suffix = fmt.Sprintf("Supported are %s UIDs and fields '%s'. All of which can at most be specified once.", o.uids, strings.Join(o.fields, ", "))
	}
	seen := map[string]bool{}
	for _, p := range splitList(order) {
		f, dir, hasDir := strings.Cut(p, ":")
		f, dir = strings.TrimSpace(f), strings.TrimSpace(dir)
		if hasDir && !strings.EqualFold(dir, "asc") && !strings.EqualFold(dir, "desc") {
			return badRequest("'%s' is not a valid sort direction. Valid values are: [ASC, DESC].", dir)
		}
		if !slices.Contains(o.fields, f) && (o.uids == "" || !ValidUID(f)) {
			return badRequest("order parameter is invalid. Cannot order by '%s'. %s", f, suffix)
		}
		if seen[f] {
			return badRequest("order parameter is invalid. '%s' are repeated. %s", f, suffix)
		}
		seen[f] = true
	}
	return nil
}

// ignoredByCentral are parameters central ignores on its tracker lists, as it ignores
// any name it does not know; the hub does the same for these, and refuses other
// unknown names, which might filter what it would not. pageNumber: Capture's search
// by a unique ID sends pageNumber=1 (the demo of 13 November 2026); central ignores it
// and answers page 1 (2.42.8 and 2.43.2.1).
var ignoredByCentral = []string{"pageNumber"}

// OfflineParams lists the query parameters each tracker read accepts offline ("single"
// is one object by UID), and those ignored as central ignores them: for the catalog
// of what works offline (internal/catalog).
func OfflineParams() (allowedParams map[string][]string, ignored []string) {
	allowedParams = map[string][]string{}
	for k, v := range allowed {
		allowedParams[k] = slices.Sorted(slices.Values(v))
	}
	return allowedParams, slices.Clone(ignoredByCentral)
}

func checkParams(collection string, q url.Values) *APIError {
	for k := range q {
		if !slices.Contains(allowed[collection], k) && !slices.Contains(ignoredByCentral, k) {
			return unsupported(k)
		}
	}
	if err := checkOrder(collection, q.Get("order")); err != nil {
		return err
	}
	if err := checkFields(q.Get("fields")); err != nil {
		return err
	}
	// includeDeleted=true (Android's download) also returns tombstones, what central
	// deleted, marked deleted (Viewer.IncludeDeleted).
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func listParam(q url.Values, names ...string) []string {
	var out []string
	for _, n := range names {
		for _, v := range q[n] {
			out = append(out, splitList(v)...)
		}
	}
	return out
}

// checkOrgUnits enforces "SELECTED only, facility only" (spec 8.2, 10.1). own is the
// org unit parameter central reads on this endpoint: orgUnits for people and
// enrollments, orgUnit for events (central ignores the other name). Central refuses
// its own parameter with a mode that already names the scope (2.42 and 2.43).
func checkOrgUnits(v *Viewer, q url.Values, required bool, own string) *APIError {
	mode := cmp.Or(q.Get("orgUnitMode"), q.Get("ouMode"))
	if (mode == "ACCESSIBLE" || mode == "CAPTURE" || mode == "ALL") && len(listParam(q, own)) > 0 {
		return &APIError{Status: 400, Code: "E1003", Message: "orgUnitMode " + mode +
			" cannot be used with orgUnits. Please remove the orgUnit parameter and try again."}
	}
	ous := listParam(q, "orgUnits", "orgUnit")
	if (mode == "ACCESSIBLE" || mode == "CAPTURE") && v.AccessibleAsFacility && len(ous) == 0 {
		return nil // offline the hub only holds facility data: search that
	}
	facilityOnly := len(ous) > 0
	for _, ou := range ous {
		facilityOnly = facilityOnly && ou == v.Facility
	}
	if (mode == "DESCENDANTS" || mode == "CHILDREN") && facilityOnly {
		return nil // a facility has no children in the hub's world: same as SELECTED
	}
	if (mode == "ACCESSIBLE" || mode == "CAPTURE") && v.AccessibleAsFacility && facilityOnly {
		return nil
	}
	if mode != "" && mode != "SELECTED" {
		return &APIError{Status: 503, Message: "needs connection: orgUnitMode " + mode + " is not supported offline", Param: "orgUnitMode=" + mode}
	}
	if len(ous) == 0 {
		if required {
			return NeedsConnection("searches without orgUnits are not supported offline")
		}
		return nil
	}
	for _, ou := range ous {
		if ou != v.Facility {
			return NeedsConnection("searches outside the facility are not supported offline")
		}
	}
	return nil
}

func paging(q url.Values) (page, size int, paged, totals bool, err *APIError) {
	page, size, paged = 1, 50, true
	if s := q.Get("page"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 1 {
			return 0, 0, false, false, badRequest("page must be greater than or equal to 1")
		}
		page = n
	}
	if s := q.Get("pageSize"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 1 {
			return 0, 0, false, false, badRequest("pageSize must be greater than or equal to 1")
		}
		size = n
	}
	if q.Get("paging") == "false" || q.Get("skipPaging") == "true" {
		paged = false
	}
	totals = q.Get("totalPages") == "true"
	return
}

// parseTime accepts the date forms DHIS2 accepts in query parameters.
func parseTime(s string) (time.Time, bool) {
	// DHIS2's own form first: stored values use it.
	for _, l := range []string{DHIS2Layout, time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type timeFilter struct {
	field         string
	after, before string
}

func (f timeFilter) match(data M, q url.Values) (bool, *APIError) {
	if q.Get(f.after) == "" && q.Get(f.before) == "" {
		return true, nil // no bound: nothing to parse (this ran for every object of every search)
	}
	val, _ := parseTime(Str(data, f.field))
	if s := q.Get(f.after); s != "" {
		t, ok := parseTime(s)
		if !ok {
			return false, badRequest("invalid date for %s: %s", f.after, s)
		}
		if Str(data, f.field) == "" || val.Before(t) {
			return false, nil
		}
	}
	if s := q.Get(f.before); s != "" {
		t, ok := parseTime(s)
		if !ok {
			return false, badRequest("invalid date for %s: %s", f.before, s)
		}
		if Str(data, f.field) == "" || val.After(t) {
			return false, nil
		}
	}
	return true, nil
}

// splitUnescaped splits on sep, honouring DHIS2's "/" escape character.
func splitUnescaped(s string, sep byte) []string {
	var out []string
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '/' && i+1 < len(s) && (s[i+1] == sep || s[i+1] == '/'):
			b.WriteByte(s[i+1])
			i++
		case s[i] == sep:
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteByte(s[i])
		}
	}
	return append(out, b.String())
}

func attrValues(m M, listKey, idKey string) map[string]string {
	out := map[string]string{}
	for _, a := range list(m, listKey) {
		out[Str(a, idKey)] = fmt.Sprint(a["value"])
	}
	return out
}

// sortItems applies "order=field:dir,field:dir" to objects.
func sortObjs(objs []*Obj, order string, attrKey func(*Obj, string) string) {
	type key struct {
		field string
		desc  bool
	}
	var keys []key
	for _, p := range splitList(order) {
		f, dir, _ := strings.Cut(p, ":")
		keys = append(keys, key{f, strings.EqualFold(dir, "desc")})
	}
	if len(keys) == 0 {
		keys = []key{{"createdAt", false}}
	}
	if keys[0].field != "createdAt" {
		// Central breaks ties on any order column by creation time, newest first,
		// whatever the column's direction (measured on 2.42: order=<column>:<dir>
		// returns the same sequence as order=<column>:<dir>,createdAt:desc, for
		// occurredAt, scheduledAt and attributes alike).
		keys = append(keys, key{"createdAt", true})
	}
	keys = append(keys, key{"uid", true}) // stable tie-breaker, descending as central's
	// Each object's sort values once, not on every comparison (map lookups in the
	// comparator were a seventh of a search's cost; docs/PERFORMANCE.md).
	type row struct {
		o    *Obj
		vals []string
	}
	rows := make([]row, len(objs))
	for i, o := range objs {
		vals := make([]string, len(keys))
		for j, k := range keys {
			switch {
			case k.field == "uid":
				vals[j] = o.UID
			case valueOrder(k.field) && attrKey != nil:
				vals[j] = attrKey(o, k.field)
			default:
				vals[j] = Str(o.Data, k.field)
			}
		}
		rows[i] = row{o, vals}
	}
	slices.SortStableFunc(rows, func(a, b row) int {
		for j, k := range keys {
			c := strings.Compare(a.vals[j], b.vals[j])
			if (a.vals[j] == "") != (b.vals[j] == "") {
				// No value sorts as central's database sorts NULL: after every value,
				// so last ascending and first descending.
				c = 1
				if b.vals[j] == "" {
					c = -1
				}
			}
			if c != 0 {
				if k.desc {
					return -c
				}
				return c
			}
		}
		return 0
	})
	for i, r := range rows {
		objs[i] = r.o
	}
}

// --- rendering ---------------------------------------------------------------

func (ix *Index) visible(v *Viewer, objs []*Obj) []*Obj {
	bm := ix.bitmapOf(v.UserID) // once, not a lock per object
	var out []*Obj
	for _, o := range objs {
		if ix.visibleWith(v, bm, o) {
			out = append(out, o)
		}
	}
	return out
}

// visibleWith is CanRead with the user's bitmap already in hand.
func (ix *Index) visibleWith(v *Viewer, bm bitmap, o *Obj) bool {
	if o.Origin == store.OriginCentral {
		return v.Access != nil && o.OwnerOrgUnit == v.Facility && (!o.Deleted || v.IncludeDeleted) && !o.Stub &&
			bm.has(o.Slot) && accessAllows(v, o)
	}
	return ix.CanRead(v, o)
}

func anyList(v any) []any {
	l, _ := v.([]any)
	return l
}

func filterAttributes(v *Viewer, tet string, attrs any) []any {
	arr, _ := attrs.([]any)
	out := []any{}
	for _, a := range arr {
		m, _ := a.(M)
		if v.Catalog != nil && v.Catalog.ReadableAttribute(v.Access, tet, Str(m, "attribute")) {
			out = append(out, a)
		}
	}
	return out
}

// scopeAttributes keeps the attributes central shows on a tracked entity: those of
// every tracked entity type, plus, with a program, that program's own
// (TrackedEntityAggregate.getAllowedAttributeUids in 2.42). Attributes of the user's
// other programs stay out.
func scopeAttributes(v *Viewer, tet, program string, attrs []any) []any {
	if v.Catalog == nil {
		return []any{}
	}
	keep := map[string]bool{}
	for id := range v.Catalog.TypeAttributes {
		keep[id] = true
	}
	for _, a := range v.Catalog.TETAttributes[tet] {
		keep[a.ID] = true
	}
	if p := v.Catalog.Programs[program]; p != nil && v.Access.Program(program).Read {
		for _, a := range p.Attributes {
			keep[a.ID] = true
		}
	}
	out := []any{}
	for _, a := range attrs {
		if m, _ := a.(M); keep[Str(m, "attribute")] {
			out = append(out, a)
		}
	}
	return out
}

// newestAttributes returns the attribute values of o, a tracked entity or an
// enrollment, each taken from the newest copy that holds it: o itself, the tracked
// entity of an enrollment, or the enrollments given with a tracked entity. Clients
// send an attribute under the person or under an enrollment, and the hub keeps both
// copies as they came. A copy with a change central has not yet taken (waiting in
// the outbox, or refused) is newest; otherwise the later updatedAt. The caller still
// limits the result to the attributes the request shows.
func (ix *Index) newestAttributes(v *Viewer, o *Obj, enrs []*Obj) []any {
	copies := []*Obj{o}
	if o.Kind == store.KindEnrollment {
		if te := ix.Get(o.TE); te != nil && ix.CanRead(v, te) {
			copies = append(copies, te)
		}
	} else {
		copies = append(copies, enrs...)
	}
	local := func(c *Obj) bool { return c.SyncState == store.SyncPending || c.SyncState == store.SyncRejected }
	// Oldest first, so that each later copy's values replace the earlier ones.
	slices.SortStableFunc(copies, func(a, b *Obj) int {
		if la, lb := local(a), local(b); la != lb {
			if la {
				return 1
			}
			return -1
		}
		return strings.Compare(a.UpdatedAt, b.UpdatedAt)
	})
	var out []any
	for _, c := range copies {
		out = mergeList(out, ix.fullFor(v, c)["attributes"], "attribute")
	}
	return out
}

// readableOwners are the entries of a stored programOwners list this answer may show:
// the programs the user may read, and with a program only that one, as central does
// (DHIS2-22370). The hub keeps one list per person, from every user's reads, and
// naming a program tells that the person is in it.
func readableOwners(v *Viewer, list any, program string) []any {
	out := []any{}
	for _, x := range anyList(list) {
		p := Str(asM(x), "program")
		if p != "" && programReadable(v, p) && (program == "" || p == program) {
			out = append(out, x)
		}
	}
	return out
}

// RenderRelationship renders a relationship. Each end is as central sent it to the
// user who read it first, so the owners of an end's person are cut to the programs
// this user may read.
func (ix *Index) RenderRelationship(v *Viewer, o *Obj) M {
	d := shallow(ix.fullFor(v, o))
	for _, side := range []string{"from", "to"} {
		te := asM(asM(d[side])["trackedEntity"])
		if _, ok := te["programOwners"]; !ok {
			continue
		}
		te = shallow(te)
		te["programOwners"] = readableOwners(v, te["programOwners"], "")
		end := shallow(asM(d[side]))
		end["trackedEntity"] = te
		d[side] = end
	}
	return d
}

func (ix *Index) RenderTE(v *Viewer, o *Obj, f *Fields, program string) M {
	d := shallow(ix.fullFor(v, o))
	if _, ok := d["attributes"]; ok {
		// Central lists the program's attributes on the tracked entity when program is
		// given; clients often send them under the enrollment only. Without a program
		// the enrollments' copies count only for the type's attributes.
		var enrs []*Obj
		for _, e := range ix.enrollmentsFor(v, o.UID) {
			if ix.CanRead(v, e) && (program == "" || e.Program == program) {
				enrs = append(enrs, e)
			}
		}
		d["attributes"] = ix.newestAttributes(v, o, enrs)
		d["attributes"] = scopeAttributes(v, o.TET, program, anyList(d["attributes"]))
	}
	enrs := ix.visible(v, ix.enrollmentsFor(v, o.UID))
	if program != "" {
		// Like central: a program-scoped answer carries that program's enrollments only
		// (the differential oracle found the hub listing all readable ones).
		enrs = slices.DeleteFunc(enrs, func(e *Obj) bool { return e.Program != program })
	}
	sortObjs(enrs, "enrolledAt", nil)
	if f.Has("programOwners") {
		owners := []any{}
		if o.Origin != store.OriginLocal { // on a person saved here the list is the client's
			owners = readableOwners(v, d["programOwners"], program)
		}
		// The hub holds an enrollment only while the facility owns it.
		for _, e := range enrs {
			if !slices.ContainsFunc(owners, func(x any) bool { return Str(asM(x), "program") == e.Program }) {
				owners = append(owners, M{"orgUnit": e.OwnerOrgUnit, "trackedEntity": o.UID, "program": e.Program})
			}
		}
		d["programOwners"] = owners
	} else {
		delete(d, "programOwners")
	}
	if f.Has("enrollments") {
		sub := f.Sub("enrollments")
		out := []any{}
		for _, e := range enrs {
			out = append(out, ix.RenderEnrollment(v, e, sub))
		}
		d["enrollments"] = out
	}
	if f.Has("relationships") {
		d["relationships"] = ix.renderRels(v, o.UID, f.Sub("relationships"))
	}
	return d
}

func (ix *Index) RenderEnrollment(v *Viewer, o *Obj, f *Fields) M {
	d := shallow(ix.fullFor(v, o))
	if f.Has("attributes") {
		tet := ""
		if te := ix.Get(o.TE); te != nil {
			tet = te.TET
		}
		// The tracked entity's copy counts only for the enrollment's program's
		// attributes: central shows those on an enrollment.
		keep := map[string]bool{}
		for _, a := range anyList(d["attributes"]) {
			m, _ := a.(M)
			keep[Str(m, "attribute")] = true
		}
		if v.Catalog != nil {
			if p := v.Catalog.Programs[o.Program]; p != nil {
				for _, a := range p.Attributes {
					keep[a.ID] = true
				}
			}
		}
		attrs := slices.DeleteFunc(ix.newestAttributes(v, o, nil), func(a any) bool {
			m, _ := a.(M)
			return !keep[Str(m, "attribute")]
		})
		d["attributes"] = filterAttributes(v, tet, attrs)
	} else {
		delete(d, "attributes")
	}
	if f.Has("events") {
		evs := ix.visible(v, ix.eventsFor(v, o.UID))
		sortObjs(evs, "occurredAt,scheduledAt", nil)
		sub := f.Sub("events")
		out := []any{}
		for _, e := range evs {
			out = append(out, ix.RenderEvent(v, e, sub))
		}
		d["events"] = out
	}
	if f.Has("relationships") {
		d["relationships"] = ix.renderRels(v, o.UID, f.Sub("relationships"))
	}
	return d
}

func (ix *Index) RenderEvent(v *Viewer, o *Obj, f *Fields) M {
	d := shallow(ix.fullFor(v, o))
	if f.Has("relationships") {
		d["relationships"] = ix.renderRels(v, o.UID, f.Sub("relationships"))
	}
	return d
}

func (ix *Index) renderRels(v *Viewer, uid string, _ *Fields) []any {
	rels := ix.visible(v, ix.relationshipsFor(v, uid))
	sortObjs(rels, "createdAt", nil)
	out := []any{}
	for _, r := range rels {
		out = append(out, ix.RenderRelationship(v, r))
	}
	return out
}

// GetOne renders a single object for /api/tracker/<collection>/<uid>.
func (ix *Index) GetOne(v *Viewer, collection, uid string, q url.Values) (M, *APIError) {
	if err := checkParams("single", q); err != nil {
		return nil, err
	}
	kind := map[string]string{"trackedEntities": store.KindTrackedEntity, "enrollments": store.KindEnrollment,
		"events": store.KindEvent, "relationships": store.KindRelationship}[collection]
	o := ix.Get(uid)
	v.IncludeDeleted = q.Get("includeDeleted") == "true"
	if o != nil && o.Kind == kind && o.Deleted && !v.IncludeDeleted {
		// Deleted on central: not found, as central answers, for whoever could read it.
		v.IncludeDeleted = true
		readable := ix.CanRead(v, o)
		v.IncludeDeleted = false
		if readable {
			return nil, &APIError{Status: 404, Message: strings.ToUpper(kind[:1]) + kind[1:] + " with id " + uid + " could not be found."}
		}
	}
	if o == nil || o.Kind != kind || !ix.CanRead(v, o) {
		// Same answer for "not here" and "not visible", so nothing leaks (spec 8.2).
		return nil, NeedsConnection(strings.TrimSuffix(kind, "") + " " + uid + " is not available offline")
	}
	fields := ParseFields(cmp.Or(q.Get("fields"), "*"))
	if q.Get("fields") == "" {
		fields = FieldsOrDefault(collection, "")
	}
	ix.prefetch(v, []*Obj{o}, fields)
	switch kind {
	case store.KindTrackedEntity:
		if p := q.Get("program"); p != "" {
			if err := ix.programCheck(v, p); err != nil {
				return nil, err
			}
			// Owned by another facility in this program: central decides whether this
			// user may open it (ownership, temporary ownership), so offline it may not.
			if owner := ProgramOwner(o, p); (owner != "" && owner != v.Facility) || ix.ownedElsewhere(o.UID, p, v.Facility) {
				return nil, NeedsConnection("tracked entity " + uid + " is owned by another org unit in program " + p)
			}
		}
		return fields.Project(ix.RenderTE(v, o, fields, q.Get("program"))).(M), nil
	case store.KindEnrollment:
		return fields.Project(ix.RenderEnrollment(v, o, fields)).(M), nil
	case store.KindEvent:
		return fields.Project(ix.RenderEvent(v, o, fields)).(M), nil
	}
	return ix.RenderRelationship(v, o), nil
}
