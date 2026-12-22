package tracker

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/access"
	"github.com/dhis2/facility-hub/internal/store"
)

// TrackerType is the DHIS2 import report name for a kind.
func TrackerType(kind string) string {
	return map[string]string{store.KindTrackedEntity: "TRACKED_ENTITY", store.KindEnrollment: "ENROLLMENT",
		store.KindEvent: "EVENT", store.KindRelationship: "RELATIONSHIP"}[kind]
}

// ErrorReport mirrors one entry of validationReport.errorReports.
type ErrorReport struct {
	Message     string `json:"message"`
	ErrorCode   string `json:"errorCode"`
	TrackerType string `json:"trackerType"`
	UID         string `json:"uid"`
}

// Stats mirrors the import report stats object.
type Stats struct {
	Created int `json:"created"`
	Updated int `json:"updated"`
	Deleted int `json:"deleted"`
	Ignored int `json:"ignored"`
	Total   int `json:"total"`
}

// ObjectResult is the outcome for one object.
type ObjectResult struct {
	Kind    string
	UID     string
	Created bool
	Errors  []ErrorReport
}

// ImportOutcome is the result of an offline import (spec 10.2).
type ImportOutcome struct {
	Results  []*ObjectResult
	Errors   []ErrorReport
	Accepted []*Obj
	Flat     M // accepted objects as a flat payload, for the outbox
	Refs     []store.OutboxRef
	// Parents are UIDs the accepted objects reference (used for depends_on_seq).
	Parents []string
	// Atomic is set when atomicMode=ALL rejected everything because of an error.
	Atomic bool
	// Bases are central's updatedAt of the copies these saves edit, by UID, for objects
	// the hub held as central's: the overwrite count (sync/overwrites.go).
	Bases map[string]string
}

func (o *ImportOutcome) Stats() (total Stats, byType map[string]Stats) {
	byType = map[string]Stats{}
	for _, r := range o.Results {
		s := byType[r.Kind]
		switch {
		case len(r.Errors) > 0 || o.Atomic:
			s.Ignored++
		case r.Created:
			s.Created++
		default:
			s.Updated++
		}
		s.Total++
		byType[r.Kind] = s
	}
	for _, s := range byType {
		total.Created += s.Created
		total.Updated += s.Updated
		total.Ignored += s.Ignored
		total.Total += s.Total
	}
	return
}

// Importer validates a payload against the index for one user.
type Importer struct {
	Ix       *Index
	V        *Viewer
	Username string
	UserUID  string
	// FirstName and Surname complete the author in the hub's own copy, as central
	// names it (createdBy, updatedBy); never in what is pushed. eRegisters drops a
	// record whose author lacks them (FINDINGS.md, I7c).
	FirstName, Surname string
	DefaultAOC         string // default attribute option combo UID
	Strategy           string // CREATE, UPDATE, CREATE_AND_UPDATE
	// AtomicAll rejects the whole payload if any object fails (atomicMode=ALL, central's
	// default). Accepting part of it left orphan tracked entities (FINDINGS.md).
	AtomicAll bool
	Now       time.Time
	// ClockBehind: the hub's clock is behind the newest time central has shown it
	// (core.Hub.ClockBehind), so the future-date check leaves the dates to central.
	ClockBehind bool
	pending     map[string]*Obj // accepted in this payload
	rejected    map[string]bool
	outcome     *ImportOutcome
	parentsSeen map[string]bool
}

// Import validates every object, accepting what passes (atomicMode=OBJECT behaviour).
// Nothing is written; the caller persists Accepted.
func (im *Importer) Import(payload M) *ImportOutcome {
	im.pending, im.rejected, im.parentsSeen = map[string]*Obj{}, map[string]bool{}, map[string]bool{}
	im.outcome = &ImportOutcome{Flat: M{"trackedEntities": []any{}, "enrollments": []any{}, "events": []any{}, "relationships": []any{}}}
	if im.Strategy == "" {
		im.Strategy = "CREATE_AND_UPDATE"
	}
	AssignUIDs(payload)
	for _, it := range Flatten(payload) {
		res := &ObjectResult{Kind: it.Kind, UID: it.UID}
		im.outcome.Results = append(im.outcome.Results, res)
		obj, created, errs := im.validate(it)
		if len(errs) > 0 {
			res.Errors = errs
			im.outcome.Errors = append(im.outcome.Errors, errs...)
			if it.UID != "" {
				im.rejected[it.UID] = true
			}
			continue
		}
		res.Created = created
		if prev := im.Ix.Get(obj.UID); prev != nil && im.pending[obj.UID] == nil && prev.Origin == store.OriginCentral &&
			prev.SyncState == store.SyncSynced && prev.UpdatedAt != "" && obj.Kind != store.KindRelationship {
			if im.outcome.Bases == nil {
				im.outcome.Bases = map[string]string{}
			}
			im.outcome.Bases[obj.UID] = prev.UpdatedAt // the overwrite count (sync/overwrites.go)
		}
		im.pending[obj.UID] = obj
		im.outcome.Accepted = append(im.outcome.Accepted, obj)
		im.outcome.Refs = append(im.outcome.Refs, store.OutboxRef{UID: obj.UID, Kind: obj.Kind, Created: created})
		key := map[string]string{store.KindTrackedEntity: "trackedEntities", store.KindEnrollment: "enrollments",
			store.KindEvent: "events", store.KindRelationship: "relationships"}[it.Kind]
		im.outcome.Flat[key] = append(im.outcome.Flat[key].([]any), it.Data)
	}
	for p := range im.parentsSeen {
		im.outcome.Parents = append(im.outcome.Parents, p)
	}
	if im.AtomicAll && len(im.outcome.Errors) > 0 && len(im.outcome.Accepted) > 0 {
		im.outcome.Accepted, im.outcome.Refs, im.outcome.Parents = nil, nil, nil
		im.outcome.Flat = M{"trackedEntities": []any{}, "enrollments": []any{}, "events": []any{}, "relationships": []any{}}
		im.outcome.Atomic = true
	}
	return im.outcome
}

func (im *Importer) errf(it *Item, code, format string, a ...any) []ErrorReport {
	return []ErrorReport{{Message: fmt.Sprintf(format, a...), ErrorCode: code, TrackerType: TrackerType(it.Kind), UID: it.UID}}
}

// resolve finds a referenced object in this payload or in the index (if readable).
// It returns (nil, true) when the parent was rejected earlier in this payload.
func (im *Importer) resolve(uid string) (o *Obj, parentRejected bool) {
	if im.rejected[uid] {
		return nil, true
	}
	if p := im.pending[uid]; p != nil {
		return p, false
	}
	if o := im.Ix.Get(uid); im.Ix.CanRead(im.V, o) {
		im.parentsSeen[uid] = true
		return o, false
	}
	return nil, false
}

// readable reports whether the user may see a stored object, or could until central
// deleted it.
func (im *Importer) readable(o *Obj) bool {
	v := *im.V
	v.IncludeDeleted = true
	return im.Ix.CanRead(&v, o)
}

func (im *Importer) existing(it *Item) (*Obj, []ErrorReport) {
	old := im.pending[it.UID]
	if old == nil {
		old = im.Ix.Get(it.UID)
	}
	if im.pending[it.UID] == nil && ((old == nil && im.Strategy == "UPDATE") || (old != nil && !im.readable(old))) {
		// The same answer for a record the hub lacks and one this user may not see, of
		// any kind or deleted: central decides on both, and nothing tells which it is.
		return nil, im.errf(it, "E1000", "needs connection: %s `%s` is not available offline", it.Kind, it.UID)
	}
	if old != nil && old.Kind != it.Kind {
		return nil, im.errf(it, "E1048", "Object: `%s`, uid: `%s`, is already used by another object", TrackerType(it.Kind), it.UID)
	}
	switch {
	case old != nil && old.Deleted:
		// A tombstone: central refuses to change what it deleted, with these codes.
		code := map[string]string{store.KindTrackedEntity: "E1114", store.KindEnrollment: "E1113",
			store.KindEvent: "E1082", store.KindRelationship: "E4017"}[it.Kind]
		return nil, im.errf(it, code, "%s: `%s`, is already deleted and can't be modified.", TrackerType(it.Kind), it.UID)
	case old != nil && im.Strategy == "CREATE":
		return nil, im.errf(it, "E1030", "%s `%s` already exists", it.Kind, it.UID)
	}
	if old != nil {
		im.parentsSeen[it.UID] = true
	}
	return old, nil
}

// author is the user who writes, as central gives createdBy and updatedBy. It goes
// into the hub's copy only: the outbox keeps what the client sent.
func (im *Importer) author() M {
	by := M{"uid": im.UserUID, "username": im.Username}
	if im.FirstName != "" || im.Surname != "" {
		by["firstName"], by["surname"] = im.FirstName, im.Surname
	}
	return by
}

func (im *Importer) newObj(it *Item, old *Obj) *Obj {
	now := DHIS2Time(im.Now)
	var data M
	if old != nil {
		full := im.Ix.Full(old)
		data = Merge(clone(full), it.Data)
		// Who created an object is not the client's to change (review L3).
		for _, k := range []string{"createdAt", "createdBy"} {
			if v, ok := full[k]; ok {
				data[k] = v
			} else {
				delete(data, k)
			}
		}
	} else {
		data = clone(it.Data)
		data["createdAt"] = now
		data["createdBy"] = im.author()
	}
	data["updatedAt"] = now
	data["updatedBy"] = im.author()
	im.normalise(it.Kind, data)
	o := &Obj{UID: it.UID, Kind: it.Kind, OwnerOrgUnit: im.V.Facility, UpdatedAt: now, Origin: store.OriginLocal,
		SyncState: store.SyncPending, Data: data}
	if old != nil {
		o.Slot = old.Slot
	}
	return o
}

func (im *Importer) validate(it *Item) (*Obj, bool, []ErrorReport) {
	if it.UID == "" || !ValidUID(it.UID) {
		return nil, false, im.errf(it, "E1048", "Object: `%s`, uid: `%s`, has an invalid uid format (offline imports require client-generated UIDs)",
			TrackerType(it.Kind), it.UID)
	}
	old, errs := im.existing(it)
	if errs != nil {
		return nil, false, errs
	}
	switch it.Kind {
	case store.KindTrackedEntity:
		return im.validateTE(it, old)
	case store.KindEnrollment:
		return im.validateEnrollment(it, old)
	case store.KindEvent:
		return im.validateEvent(it, old)
	default:
		return im.validateRelationship(it, old)
	}
}

func (im *Importer) orgUnitOK(it *Item, old *Obj) []ErrorReport {
	ou := Str(it.Data, "orgUnit")
	if ou == "" && old != nil {
		return nil
	}
	if ou != im.V.Facility {
		return im.errf(it, "E1000", "needs connection: User: `%s`, has no write access to OrganisationUnit: `%s` (only the hub facility is available offline)",
			im.UserUID, ou)
	}
	return nil
}

func (im *Importer) validateTE(it *Item, old *Obj) (*Obj, bool, []ErrorReport) {
	tet := Str(it.Data, "trackedEntityType")
	if tet == "" && old != nil {
		tet = old.TET
	}
	if tet == "" {
		return nil, false, im.errf(it, "E1121", "Missing required tracked entity property: `trackedEntityType`.")
	}
	if old != nil && tet != old.TET {
		return nil, false, im.errf(it, "E1126", "Not allowed to update Tracked Entity property: trackedEntityType.")
	}
	if errs := im.orgUnitOK(it, old); errs != nil {
		return nil, false, errs
	}
	if !im.V.Access.TET(tet).Write {
		return nil, false, im.errf(it, "E1001", "User: `%s`, has no data write access to tracked entity type: `%s`.", im.UserUID, tet)
	}
	if errs := im.checkUnique(it, it.UID); errs != nil {
		return nil, false, errs
	}
	if errs := im.checkValueTypes(it); errs != nil {
		return nil, false, errs
	}
	o := im.newObj(it, old)
	o.TET = tet
	return o, old == nil, nil
}

// checkUnique rejects values of unique attributes that already exist in the store.
// Central does the authoritative check on push (spec 13.3 scenario 7). te is the person
// the values are of, whether sent under them or under an enrollment.
func (im *Importer) checkUnique(it *Item, te string) []ErrorReport {
	if im.V.Catalog == nil {
		return nil
	}
	unique := map[string]bool{}
	for _, as := range im.V.Catalog.TETAttributes {
		for _, a := range as {
			if a.Unique {
				unique[a.ID] = true
			}
		}
	}
	for _, p := range im.V.Catalog.Programs {
		for _, a := range p.Attributes {
			if a.Unique {
				unique[a.ID] = true
			}
		}
	}
	for attr, val := range attrValues(it.Data, "attributes", "attribute") {
		if !unique[attr] || val == "" {
			continue
		}
		if im.Ix.AttributeValueTaken(attr, val, te) {
			return im.errf(it, "E1064", "Non-unique attribute value `%s` for attribute `%s`", val, attr)
		}
	}
	return nil
}

func (im *Importer) validateEnrollment(it *Item, old *Obj) (*Obj, bool, []ErrorReport) {
	program := Str(it.Data, "program")
	if program == "" && old != nil {
		program = old.Program
	}
	te := it.TE
	if te == "" && old != nil {
		te = old.TE
	}
	// An enrollment stays in its program and with its person, as central decides
	// (enrollment UpdatableFieldsValidator, 2.42); access is then checked against
	// what it is in (review R-10).
	if old != nil && program != old.Program {
		return nil, false, im.errf(it, "E1127", "Not allowed to update enrollment property: program.")
	}
	if old != nil && te != old.TE {
		return nil, false, im.errf(it, "E1127", "Not allowed to update enrollment property: trackedEntity.")
	}
	pm := im.V.Catalog.Programs[program]
	if pm == nil {
		return nil, false, im.errf(it, "E1069", "needs connection: program `%s` is not cached on this hub", program)
	}
	if errs := im.checkAOC(it, Str(it.Data, "attributeOptionCombo"), pm.EnrollmentCategoryCombo); errs != nil {
		return nil, false, errs
	}
	// Before the person is looked up: without read access to its type the hub hides it.
	if errs := im.tetReadable(it, program, pm); errs != nil {
		return nil, false, errs
	}
	parent, rej := im.resolve(te)
	if rej {
		return nil, false, im.errf(it, "E5000", "%s `%s` cannot be persisted because %s `%s` referenced by it cannot be persisted.",
			TrackerType(it.Kind), it.UID, "TRACKED_ENTITY", te)
	}
	if parent == nil || parent.Kind != store.KindTrackedEntity {
		return nil, false, im.errf(it, "E1068", "needs connection: Could not find TrackedEntity: `%s`, linked to Enrollment.", te)
	}
	if parent.TET != pm.TET {
		return nil, false, im.errf(it, "E1022", "TrackedEntity: `%s`, must have same TrackedEntityType as Program `%s`.", te, program)
	}
	if errs := im.orgUnitOK(it, old); errs != nil {
		return nil, false, errs
	}
	if !im.V.Access.Program(program).Write {
		return nil, false, im.errf(it, "E1091", "User: `%s`, has no data write access to Program: `%s`.", im.UserUID, program)
	}
	// Central runs these two checks together and reports both (EnrollmentValidator).
	var errs []ErrorReport
	if old == nil {
		errs = im.enrollOnce(it, te, program, pm.OnlyEnrollOnce)
	}
	if errs = append(errs, im.checkEnrollmentDates(it, old, pm)...); len(errs) > 0 {
		return nil, false, errs
	}
	// Attributes sent under the enrollment are the person's, as on central.
	if errs := im.checkUnique(it, te); errs != nil {
		return nil, false, errs
	}
	if errs := im.checkValueTypes(it); errs != nil {
		return nil, false, errs
	}
	o := im.newObj(it, old)
	o.TE, o.Program = te, program
	im.attributesToPerson(parent, it, pm)
	if Str(o.Data, "status") == "" {
		o.Data["status"] = "ACTIVE"
	}
	o.Data["trackedEntity"], o.Data["program"] = te, program
	return o, old == nil, nil
}

// attributesToPerson gives the hub's copy of the person the values of the program's
// attributes sent under their enrollment. Central stores them as the person's, and
// searches and the unique check read the person's (review O-18). An attribute outside
// the program is left out: central refuses it (E1019). Capture sends them in both
// places, and then nothing changes here. The save stays the enrollment's: a person not
// in this payload keeps their sync state and is not pushed, and a discard of the
// refused enrollment gives them central's values again (sync/discard.go).
func (im *Importer) attributesToPerson(te *Obj, it *Item, pm *access.ProgramMeta) {
	has := attrValues(te.Data, "attributes", "attribute")
	var attrs []any
	changed := false
	for _, a := range list(it.Data, "attributes") {
		id := Str(a, "attribute")
		if slices.ContainsFunc(pm.Attributes, func(p access.AttrMeta) bool { return p.ID == id }) {
			attrs = append(attrs, a)
			changed = changed || has[id] != valueText(a["value"])
		}
	}
	if !changed {
		return
	}
	d := Merge(im.Ix.Full(te), clone(M{"attributes": attrs}))
	if im.pending[te.UID] != nil {
		te.Data = d // accepted in this payload: im.pending and the outcome hold this copy
		return
	}
	upd := te.WithData(d)
	im.pending[te.UID] = upd
	im.outcome.Accepted = append(im.outcome.Accepted, upd)
}

// tetReadable refuses an enrollment or event in a tracker program whose tracked entity
// type the user may not read, as central does (E1104, 2.42 and 2.43, checked live).
func (im *Importer) tetReadable(it *Item, program string, pm *access.ProgramMeta) []ErrorReport {
	if pm.TET != "" && !im.V.Access.TET(pm.TET).Read {
		return im.errf(it, "E1104", "User: `%s` has no data read access to Program: `%s`, TrackedEntityType: `%s`.", im.UserUID, program, pm.TET)
	}
	return nil
}

// enrollOnce applies central's checks on a new enrollment against the person's others
// in the program: where the program allows one ever, any second one (E1016), and a
// second active one (E1015); central reports both when both apply (2.42, checked live;
// its order of the two varies). A cancelled enrollment counts for neither. Stubs of pruned enrollments
// count: keeping them is what makes E1016 work offline.
func (im *Importer) enrollOnce(it *Item, te, program string, once bool) []ErrorReport {
	status := cmp.Or(Str(it.Data, "status"), "ACTIVE")
	if status == "CANCELLED" {
		return nil
	}
	var e1015, e1016 bool
	for _, e := range im.enrollmentsIn(te, program) {
		st := Str(withData(e).Data, "status")
		e1015 = e1015 || (status == "ACTIVE" && st == "ACTIVE")
		e1016 = e1016 || (once && (st == "ACTIVE" || st == "COMPLETED"))
	}
	var errs []ErrorReport
	if e1016 {
		errs = append(errs, im.errf(it, "E1016", "TrackedEntity: `%s` already has an Enrollment in Program: `%s`, and this Program only allows enrolling once.", te, program)...)
	}
	if e1015 {
		errs = append(errs, im.errf(it, "E1015", "TrackedEntity: `%s` already has an active Enrollment in Program `%s`.", te, program)...)
	}
	return errs
}

// enrollmentsIn returns te's enrollments in program the hub holds (stubs included,
// what central deleted left out) and those accepted earlier in this payload.
func (im *Importer) enrollmentsIn(te, program string) []*Obj {
	var out []*Obj
	for _, e := range im.Ix.EnrollmentsOf(te) {
		if e.Program == program && !e.Deleted && im.pending[e.UID] == nil {
			out = append(out, e)
		}
	}
	for _, e := range im.pending {
		if e.Kind == store.KindEnrollment && e.TE == te && e.Program == program {
			out = append(out, e)
		}
	}
	return out
}

func (im *Importer) validateEvent(it *Item, old *Obj) (*Obj, bool, []ErrorReport) {
	stage := Str(it.Data, "programStage")
	if stage == "" && old != nil {
		stage = old.Stage
	}
	// An event stays in its stage and enrollment, as central decides (event
	// UpdatableFieldsValidator, 2.42), so access is checked against what it is in, and
	// its program follows from the stage (E1079 below) (review R-10).
	if old != nil && stage != old.Stage {
		return nil, false, im.errf(it, "E1128", "Not allowed to update event property: programStage.")
	}
	if old != nil && old.Enrollment != "" && it.Enrollment != "" && it.Enrollment != old.Enrollment {
		return nil, false, im.errf(it, "E1128", "Not allowed to update event property: enrollment.")
	}
	program := im.V.Catalog.StageProgram[stage]
	if program == "" {
		return nil, false, im.errf(it, "E1013", "needs connection: program stage `%s` is not cached on this hub", stage)
	}
	if p := Str(it.Data, "program"); p != "" && p != program {
		return nil, false, im.errf(it, "E1079", "Event: `%s`, program: `%s` is different from program defined in program stage: `%s`.", it.UID, p, stage)
	}
	pm := im.V.Catalog.Programs[program]
	aoc, errs := im.eventAOC(it, pm.CategoryCombo)
	if errs == nil {
		errs = im.checkAOC(it, aoc, pm.CategoryCombo)
	}
	if errs != nil {
		return nil, false, errs
	}
	if errs := im.checkEventProgramRules(it, old, program, pm); errs != nil {
		return nil, false, errs
	}
	if pm.Event {
		return im.eventProgramEvent(it, old, program, stage, aoc)
	}
	if errs := im.tetReadable(it, program, pm); errs != nil {
		return nil, false, errs
	}
	enr := it.Enrollment
	if enr == "" && old != nil {
		enr = old.Enrollment
	}
	parent, rej := im.resolve(enr)
	if rej {
		return nil, false, im.errf(it, "E5000", "%s `%s` cannot be persisted because %s `%s` referenced by it cannot be persisted.",
			TrackerType(it.Kind), it.UID, "ENROLLMENT", enr)
	}
	if parent == nil || parent.Kind != store.KindEnrollment {
		return nil, false, im.errf(it, "E1033", "needs connection: Event: `%s`, Enrollment: `%s` not found.", it.UID, enr)
	}
	if parent.Program != program {
		return nil, false, im.errf(it, "E1079", "Event: `%s`, program: `%s` is different from enrollment program: `%s`.", it.UID, program, parent.Program)
	}
	if errs := im.orgUnitOK(it, old); errs != nil {
		return nil, false, errs
	}
	// An event in a tracker program needs write access to its stage (E1095, see
	// testdata/2.42/tracker_post_access_denied.json), not to the program: central
	// accepts it from a user who may only read the program's data (the write oracle,
	// synthetic profile). Reading the enrollment above needs program read access.
	if !im.V.Access.Stage(stage).Write {
		return nil, false, im.errf(it, "E1095", "User: `%s` has no data write access to ProgramStage: `%s`.", im.UserUID, stage)
	}
	if old == nil && im.stageTaken(it.UID, enr, program, stage) {
		return nil, false, im.errf(it, "E1039", "ProgramStage: `%s`, is not repeatable and an event already exists.", stage)
	}
	if errs := im.checkValueTypes(it); errs != nil {
		return nil, false, errs
	}
	o := im.newObj(it, old)
	im.setAOC(o, aoc)
	o.TE, o.Enrollment, o.Program, o.Stage = parent.TE, enr, program, stage
	o.Data["program"], o.Data["programStage"], o.Data["enrollment"], o.Data["trackedEntity"] = program, stage, enr, parent.TE
	if Str(o.Data, "status") == "" {
		o.Data["status"] = "ACTIVE"
	}
	return o, old == nil, nil
}

// checkEventProgramRules applies central's program-level event rules offline: an event
// dated in the program's expired period is refused without F_EDIT_EXPIRED (E1047, A10),
// and a completed event is not reopened without F_UNCOMPLETE_EVENT (E1083, B5).
func (im *Importer) checkEventProgramRules(it *Item, old *Obj, program string, pm *access.ProgramMeta) []ErrorReport {
	if old != nil && Str(old.Data, "status") == "COMPLETED" {
		if st := Str(it.Data, "status"); st != "" && st != "COMPLETED" && !im.V.Access.HasAuthority("F_UNCOMPLETE_EVENT") {
			return im.errf(it, "E1083", "Event: `%s` is completed and cannot be reopened without F_UNCOMPLETE_EVENT.", it.UID)
		}
	}
	if im.V.Access.HasAuthority("F_EDIT_EXPIRED") {
		return nil
	}
	occurred := Str(it.Data, "occurredAt")
	if occurred == "" && old != nil {
		occurred = Str(old.Data, "occurredAt")
	}
	status := Str(it.Data, "status")
	if status == "" && old != nil {
		status = Str(old.Data, "status")
	}
	completedAt := Str(it.Data, "completedAt")
	if completedAt == "" && status == "COMPLETED" && old != nil {
		completedAt = Str(old.Data, "completedAt")
	}
	if eventExpired(pm, occurred, completedAt, im.Now) {
		return im.errf(it, "E1047", "Event: `%s` date `%s` is not in the expiry period of program `%s`.", it.UID, occurred, program)
	}
	return nil
}

// checkEnrollmentDates applies central's future-date rule for enrollments offline
// (F4): where the program does not allow it, an enrollment date (E1020) or incident
// date (E1021) after central's today is refused. Central compares dates, not times,
// in its own time zone; im.Now is the hub's clock in that zone. The date is read as
// the wall-clock time the hub stores (NormaliseDate).
func (im *Importer) checkEnrollmentDates(it *Item, old *Obj, pm *access.ProgramMeta) []ErrorReport {
	if im.ClockBehind {
		return nil // a hub without an RTC after a power cut would refuse today's dates
	}
	today := im.Now.Format(time.DateOnly)
	var errs []ErrorReport
	for _, c := range []struct {
		field, code, label string
		allowed            *bool
	}{
		{"enrolledAt", "E1020", "Enrollment", pm.SelectEnrollmentDatesInFuture},
		{"occurredAt", "E1021", "Incident", pm.SelectIncidentDatesInFuture},
	} {
		if c.allowed == nil || *c.allowed {
			continue
		}
		v := Str(it.Data, c.field)
		if v == "" && old != nil {
			v = Str(old.Data, c.field)
		}
		if _, ok := parseTime(v); !ok {
			continue // none, or not a date the hub reads: central decides on push
		}
		if d := NormaliseDate(v); d[:len(time.DateOnly)] > today {
			errs = append(errs, im.errf(it, c.code, "%s date: `%s` cannot be a future date.", c.label, d)...)
		}
	}
	return errs
}

// eventAOC is the attribute option combination an event names, itself or by its
// category options (attributeCategoryOptions, separated by commas), as Capture web
// does: the one of combo with exactly these options, as central finds it. Options that
// make none, or not the combination also given, are refused (E1117; CategoryOption-
// ComboValidator, 2.42.7.1 and 2.43.3). An event of a program with the default
// combination takes the default, whatever options it names; central checks those.
func (im *Importer) eventAOC(it *Item, combo string) (string, []ErrorReport) {
	aoc := Str(it.Data, "attributeOptionCombo")
	var opts []string
	for _, o := range strings.Split(Str(it.Data, "attributeCategoryOptions"), ",") {
		if o = strings.TrimSpace(o); o != "" && !slices.Contains(opts, o) {
			opts = append(opts, o)
		}
	}
	if combo == "" || len(opts) == 0 || (aoc != "" && !slices.Contains(im.V.Catalog.ComboAOCs[combo], aoc)) {
		return aoc, nil // nothing to work out, or checkAOC refuses the combination
	}
	slices.Sort(opts)
	of := func(id string) bool {
		return slices.Equal(slices.Compact(slices.Sorted(slices.Values(im.V.Catalog.AOCs[id]))), opts)
	}
	if aoc != "" && of(aoc) {
		return aoc, nil
	}
	if aoc == "" {
		if i := slices.IndexFunc(im.V.Catalog.ComboAOCs[combo], of); i >= 0 {
			return im.V.Catalog.ComboAOCs[combo][i], nil
		}
	}
	return "", im.errf(it, "E1117", "CategoryOptionCombo not found for CategoryCombo `%s` and CategoryOptions `%s`.",
		cmp.Or(aoc, combo), strings.Join(opts, ", "))
}

// setAOC gives the hub's copy the combination and its options, as central lists both:
// who may read the event is decided on the combination (optionsReadable). The default
// is normalise's.
func (im *Importer) setAOC(o *Obj, aoc string) {
	if aoc != "" && aoc != im.DefaultAOC {
		o.Data["attributeOptionCombo"] = aoc
		o.Data["attributeCategoryOptions"] = strings.Join(im.V.Catalog.AOCs[aoc], ",")
	}
}

// checkAOC applies central's rule for a non-default attribute option combination
// offline: it must be one of combo's (E1055), and the user must be allowed to write
// each of its category options (E1099). combo is "" for a default combination, which
// takes no attribute option combination but the default.
func (im *Importer) checkAOC(it *Item, aoc, combo string) []ErrorReport {
	if aoc == "" || aoc == im.DefaultAOC {
		if combo != "" {
			return im.errf(it, "E1055", "Default AttributeOptionCombo is not allowed since program has non-default CategoryCombo.")
		}
		return nil
	}
	if combo == "" || !slices.Contains(im.V.Catalog.ComboAOCs[combo], aoc) {
		return im.errf(it, "E1055", "AttributeOptionCombo `%s` is not part of the program's CategoryCombo.", aoc)
	}
	if ok, missing := im.V.Access.MayWriteOptions(im.V.Catalog.AOCs[aoc]); !ok {
		return im.errf(it, "E1099", "User: `%s`, has no write access to CategoryOption: `%s`.", im.UserUID, missing)
	}
	return nil
}

// eventProgramEvent validates an event of an event program: no person or enrollment;
// the facility as org unit; data write access to the program and its stage.
func (im *Importer) eventProgramEvent(it *Item, old *Obj, program, stage, aoc string) (*Obj, bool, []ErrorReport) {
	if errs := im.orgUnitOK(it, old); errs != nil {
		return nil, false, errs
	}
	if !im.V.Access.Program(program).Write {
		return nil, false, im.errf(it, "E1091", "User: `%s`, has no data write access to Program: `%s`.", im.UserUID, program)
	}
	if !im.V.Access.Stage(stage).Write {
		return nil, false, im.errf(it, "E1095", "User: `%s` has no data write access to ProgramStage: `%s`.", im.UserUID, stage)
	}
	if errs := im.checkValueTypes(it); errs != nil {
		return nil, false, errs
	}
	o := im.newObj(it, old)
	im.setAOC(o, aoc)
	o.TE, o.Enrollment, o.Program, o.Stage = "", "", program, stage
	o.Data["program"], o.Data["programStage"] = program, stage
	delete(o.Data, "enrollment")
	delete(o.Data, "trackedEntity")
	if Str(o.Data, "status") == "" {
		o.Data["status"] = "ACTIVE"
	}
	return o, old == nil, nil
}

// stageTaken reports whether a new event would be a second one in a non-repeatable
// stage of the enrollment, counting events the hub holds and earlier ones in this
// payload, as central does (E1039).
func (im *Importer) stageTaken(uid, enr, program, stage string) bool {
	p := im.V.Catalog.Programs[program]
	if p == nil || !slices.Contains(p.NonRepeatable, stage) {
		return false
	}
	for _, ev := range im.Ix.EventsOf(enr) {
		if ev.UID != uid && ev.Stage == stage && ev.Data["deleted"] != true {
			return true
		}
	}
	for _, ev := range im.pending {
		if ev.UID != uid && ev.Kind == store.KindEvent && ev.Enrollment == enr && ev.Stage == stage {
			return true
		}
	}
	return false
}

func (im *Importer) validateRelationship(it *Item, old *Obj) (*Obj, bool, []ErrorReport) {
	rt := Str(it.Data, "relationshipType")
	if rt == "" {
		return nil, false, im.errf(it, "E1124", "Missing required relationship property: `relationshipType`.")
	}
	// The types the user's access list names are all central has (refresh.go reads
	// every type with paging off); a list from before they were read decides nothing.
	if types := im.V.Access.RelationshipTypes; types != nil {
		perm, ok := types[rt]
		if !ok {
			return nil, false, im.errf(it, "E4006", "Could not find RelationshipType: `%s`.", rt)
		}
		if !perm.Write {
			return nil, false, im.errf(it, "E4020", "User: `%s` has no write access to relationship: `%s`.", im.UserUID, it.UID)
		}
	}
	for _, ref := range []Ref{it.From, it.To} {
		p, rej := im.resolve(ref.UID)
		if rej {
			return nil, false, im.errf(it, "E5000", "%s `%s` cannot be persisted because %s `%s` referenced by it cannot be persisted.",
				"RELATIONSHIP", it.UID, strings.ToUpper(ref.Kind), ref.UID)
		}
		if p == nil {
			return nil, false, im.errf(it, "E4012", "needs connection: Could not find `%s`: `%s`, linked to Relationship.", ref.Kind, ref.UID)
		}
		// An end is of the kind its reference names, never a relationship (review
		// R-01): central does not find it (E4012).
		if p.Kind != ref.Kind {
			return nil, false, im.errf(it, "E4012", "Could not find `%s`: `%s`, linked to relationship.", ref.Kind, ref.UID)
		}
	}
	o := im.newObj(it, old)
	return o, old == nil, nil
}

// normalise gives locally written objects the fields central always returns; Capture
// crashes on an event without dataValues or notes.
func (im *Importer) normalise(kind string, d M) {
	def := func(k string, v any) {
		if _, ok := d[k]; !ok || d[k] == nil {
			d[k] = v
		}
	}
	// Deletes are refused offline (a tombstone cannot be changed, see existing), so a
	// client's "deleted" is never the hub's: true hid the record from everyone, and a
	// value of another type broke every list with the row in it (review R-02).
	d["deleted"] = false
	delete(d, "hubStub") // the hub's own mark of a pruned enrollment, never a client's
	for _, k := range []string{"occurredAt", "scheduledAt", "enrolledAt", "completedAt", "createdAtClient", "updatedAtClient"} {
		if v, ok := d[k].(string); ok && v != "" {
			d[k] = NormaliseDate(v)
		}
	}
	switch kind {
	case store.KindTrackedEntity:
		def("attributes", []any{})
		def("inactive", false)
		def("potentialDuplicate", false)
	case store.KindEnrollment:
		def("attributes", []any{})
		def("notes", []any{})
		def("followUp", false)
	case store.KindEvent:
		def("dataValues", []any{})
		def("notes", []any{})
		def("followUp", false)
		if Str(d, "attributeOptionCombo") == "" && im.DefaultAOC != "" {
			d["attributeOptionCombo"] = im.DefaultAOC
		}
		if s, ok := d["attributeCategoryOptions"].(string); ok && s == "" {
			delete(d, "attributeCategoryOptions")
		}
	}
}

// NormaliseDate turns the date forms clients send ("2026-10-07", "2026-10-07T08:30:00Z")
// into central's "2026-10-07T00:00:00.000". The Android SDK cannot parse a bare date.
func NormaliseDate(v string) string {
	t, ok := parseTime(v)
	if !ok {
		return v
	}
	return DHIS2Time(t)
}
