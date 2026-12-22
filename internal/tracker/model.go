// Package tracker holds the hub's tracker data model: flattening nested payloads into
// stored objects, the index over the store (spec 9.3), visibility rules (spec 8.2), local
// queries (spec 10.1) and offline import validation (spec 10.2).
package tracker

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/store"
)

// M is a decoded JSON object.
type M = map[string]any

// Obj is one tracker object in the index.
type Obj struct {
	UID, Kind, TE, Enrollment, Program, Stage, TET, OwnerOrgUnit string
	UpdatedAt                                                    string
	Origin, SyncState                                            string
	Data                                                         M      // payload without nested children
	Slot                                                         uint32 // in the visibility bitmaps (visibility.go)
	Deleted                                                      bool   // a tombstone: deleted on central
	Stub                                                         bool   // an enrollment pruned to a stub (tracker retention): never read
	// slim: Data holds only what queries filter and sort on (slim.go); the full
	// payload is in the store (Index.Full).
	slim bool
	// raw: a search's row whose slim data is not decoded yet (Data is nil; withData).
	raw []byte
}

// Children keys that are stored as separate objects, never inside a payload.
var childKeys = []string{"enrollments", "events", "relationships"}

var uidRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9]{10}$`)

func ValidUID(s string) bool { return uidRe.MatchString(s) }

func Str(m M, k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return s
}

func list(m M, k string) []M {
	arr, _ := m[k].([]any)
	var out []M
	for _, v := range arr {
		if o, ok := v.(M); ok {
			out = append(out, o)
		}
	}
	return out
}

// Ref is one side of a relationship.
type Ref struct{ Kind, UID string }

func RelRef(side M) Ref {
	for _, k := range []string{"trackedEntity", "enrollment", "event"} {
		switch v := side[k].(type) {
		case M:
			if u := Str(v, k); u != "" {
				return Ref{k, u}
			}
		case string:
			if v != "" {
				return Ref{k, v}
			}
		}
	}
	return Ref{}
}

// Item is one object of an import payload, with its parent references resolved from
// nesting where the client omitted them.
type Item struct {
	Kind string
	UID  string
	Data M
	// Parent references (from nesting or explicit fields).
	TE, Enrollment string
	From, To       Ref
}

// Flatten turns a nested or flat tracker payload into items in dependency order:
// tracked entities, enrollments, events, relationships.
func Flatten(payload M) []*Item {
	var tes, enrs, evs, rels []*Item
	var addRel func(r M)
	addRel = func(r M) {
		it := &Item{Kind: store.KindRelationship, UID: Str(r, "relationship"), Data: strip(r)}
		it.From, it.To = RelRef(asM(r["from"])), RelRef(asM(r["to"]))
		rels = append(rels, it)
	}
	addEvent := func(e M, te, enr string) {
		it := &Item{Kind: store.KindEvent, UID: Str(e, "event"), Data: strip(e)}
		it.Enrollment = firstNonEmpty(Str(e, "enrollment"), enr)
		it.TE = firstNonEmpty(Str(e, "trackedEntity"), te)
		if it.Enrollment != "" {
			it.Data["enrollment"] = it.Enrollment
		}
		evs = append(evs, it)
		for _, r := range list(e, "relationships") {
			addRel(r)
		}
	}
	addEnrollment := func(e M, te string) {
		it := &Item{Kind: store.KindEnrollment, UID: Str(e, "enrollment"), Data: strip(e)}
		it.TE = firstNonEmpty(Str(e, "trackedEntity"), te)
		if it.TE != "" {
			it.Data["trackedEntity"] = it.TE
		}
		enrs = append(enrs, it)
		for _, ev := range list(e, "events") {
			addEvent(ev, it.TE, it.UID)
		}
		for _, r := range list(e, "relationships") {
			addRel(r)
		}
	}
	for _, t := range list(payload, "trackedEntities") {
		it := &Item{Kind: store.KindTrackedEntity, UID: Str(t, "trackedEntity"), Data: strip(t)}
		tes = append(tes, it)
		for _, e := range list(t, "enrollments") {
			addEnrollment(e, it.UID)
		}
		for _, r := range list(t, "relationships") {
			addRel(r)
		}
	}
	for _, e := range list(payload, "enrollments") {
		addEnrollment(e, "")
	}
	for _, e := range list(payload, "events") {
		addEvent(e, "", "")
	}
	for _, r := range list(payload, "relationships") {
		addRel(r)
	}
	out := append(tes, enrs...)
	out = append(out, evs...)
	return append(out, rels...)
}

// Flat is the flat payload of items, as the hub sends and keeps saves.
func Flat(items []*Item) M {
	out := M{"trackedEntities": []any{}, "enrollments": []any{}, "events": []any{}, "relationships": []any{}}
	for _, it := range items {
		key := map[string]string{store.KindTrackedEntity: "trackedEntities", store.KindEnrollment: "enrollments",
			store.KindEvent: "events", store.KindRelationship: "relationships"}[it.Kind]
		out[key] = append(out[key].([]any), it.Data)
	}
	return out
}

func asM(v any) M { m, _ := v.(M); return m }

func strip(m M) M {
	out := M{}
	for k, v := range m {
		out[k] = v
	}
	for _, k := range childKeys {
		delete(out, k)
	}
	return out
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// Merge applies an incoming payload onto the stored one. Top-level keys are replaced;
// attributes, data values and notes are merged by their identifying key so a partial
// response (for example one program's attributes) does not drop the rest.
func Merge(old, incoming M) M {
	if old == nil {
		return incoming
	}
	out := M{}
	for k, v := range old {
		out[k] = v
	}
	for k, v := range incoming {
		switch k {
		case "attributes":
			out[k] = mergeList(old[k], v, "attribute")
		case "dataValues":
			out[k] = mergeList(old[k], v, "dataElement")
		case "notes":
			out[k] = mergeList(old[k], v, "note")
		default:
			out[k] = v
		}
	}
	return out
}

func mergeList(old, incoming any, key string) []any {
	oldArr, _ := old.([]any)
	newArr, _ := incoming.([]any)
	pos := map[string]int{}
	out := make([]any, 0, len(oldArr)+len(newArr))
	for _, v := range oldArr {
		if m, ok := v.(M); ok {
			pos[Str(m, key)] = len(out)
		}
		out = append(out, v)
	}
	for _, v := range newArr {
		m, ok := v.(M)
		if !ok {
			continue
		}
		if i, ok := pos[Str(m, key)]; ok && Str(m, key) != "" {
			out[i] = v
		} else {
			pos[Str(m, key)] = len(out)
			out = append(out, v)
		}
	}
	return out
}

// DHIS2Time formats t as DHIS2 writes times: without an offset, in t's own location
// (pass it in central's time zone: core.Hub.CentralTime).
func DHIS2Time(t time.Time) string { return t.Format(DHIS2Layout) }

// DHIS2Layout is how DHIS2 writes times: milliseconds, no offset.
const DHIS2Layout = "2006-01-02T15:04:05.000"

// shallow copies the top level of a payload for rendering, which only replaces
// top-level fields: the payload belongs to this request, and nothing below the top
// level is changed. A deep copy (clone) of every rendered object was a large part of
// an Android download page's cost (docs/PERFORMANCE.md).
func shallow(m M) M {
	out := make(M, len(m)+4)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func clone(m M) M {
	b, _ := json.Marshal(m)
	var out M
	json.Unmarshal(b, &out)
	return out
}

var backticked = regexp.MustCompile("`([^`]*)`")

// Redact removes values from a DHIS2 error message, keeping what is quoted only when it
// is an identifier or a metadata type or field name. Central quotes the offending value
// in some messages (E1064 "Non-unique attribute value `...`"), and issue reports and the
// admin page must not carry patient values (spec 11.2, 12).
func Redact(msg string) string {
	return backticked.ReplaceAllStringFunc(msg, func(s string) string {
		inner := s[1 : len(s)-1]
		if ValidUID(inner) || quotedNames[inner] {
			return s
		}
		return "`***`"
	})
}

// quotedNames are the metadata type and field names central's messages quote.
var quotedNames = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`TrackedEntity Enrollment Event Relationship DataElement TrackedEntityAttribute
		Attribute Program ProgramStage OrganisationUnit TrackedEntityType CategoryOptionCombo CategoryOption Option
		OptionSet RelationshipType User Note trackedEntity trackedEntities trackedEntityType enrollment event
		relationship program programStage orgUnit attributeOptionCombo dataElement attribute occurredAt
		enrolledAt scheduledAt status`) {
		quotedNames[n] = true
	}
}

// refKeys hold references to metadata or tracker objects, not values a person entered.
var refKeys = map[string]bool{"trackedEntity": true, "enrollment": true, "event": true, "relationship": true,
	"program": true, "programStage": true, "orgUnit": true, "trackedEntityType": true, "attribute": true,
	"dataElement": true, "attributeOptionCombo": true, "attributeCategoryOptions": true, "relationshipType": true,
	"status": true, "note": true, "dataSet": true, "categoryOptionCombo": true}

// SentValues are the values in these payloads that someone entered or that describe a
// person (attribute and data values, notes, dates, names): everything but references
// (refKeys) and booleans. MaskMessage hides them wherever central quotes them.
func SentValues(payloads ...M) []string {
	seen := map[string]bool{}
	var walk func(k string, v any)
	walk = func(k string, v any) {
		switch x := v.(type) {
		case M:
			for kk, vv := range x {
				walk(kk, vv)
			}
		case []any:
			for _, vv := range x {
				walk(k, vv)
			}
		case string:
			if !refKeys[k] {
				seen[strings.TrimSpace(x)] = true
			}
		case float64, json.Number:
			if !refKeys[k] {
				seen[fmt.Sprint(x)] = true
			}
		}
	}
	for _, p := range payloads {
		walk("", p)
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		if len(v) >= 3 {
			out = append(out, v)
		}
	}
	// Longest first, so a value inside a longer one does not leave the rest behind.
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

var longNumber = regexp.MustCompile(`[0-9]{3,}`)

// MaskMessage is a message from central fit to leave the hub: every value the hub sent
// (SentValues) is masked wherever it appears, what is quoted stays only when Redact
// keeps it, and long numbers outside quotes are masked. A message that quotes nothing
// is left out, since its free text could carry a value no rule catches (review M6).
func MaskMessage(msg string, sent []string) string {
	if !strings.Contains(msg, "`") {
		return ""
	}
	for _, v := range sent {
		msg = strings.ReplaceAll(msg, v, "***")
	}
	msg = Redact(msg)
	parts := strings.Split(msg, "`")
	for i := 0; i < len(parts); i += 2 { // outside the quotes
		parts[i] = longNumber.ReplaceAllString(parts[i], "***")
	}
	return strings.Join(parts, "`")
}

// OutgoingReports reduces error reports to what may leave the hub: their structured
// fields, and their messages masked (MaskMessage) against the values the hub sent.
func OutgoingReports(reps []ErrorReport, sent []string) []ErrorReport {
	out := make([]ErrorReport, len(reps))
	for i, r := range reps {
		out[i] = ErrorReport{ErrorCode: r.ErrorCode, TrackerType: r.TrackerType, UID: r.UID, Message: MaskMessage(r.Message, sent)}
	}
	return out
}

// OutgoingMessage is an issue message safe to leave the hub: the error codes when
// central sent error reports, a message the hub wrote itself, or a fixed text.
func OutgoingMessage(msg string, reps []ErrorReport) string {
	if msg == NoLoginMessage || msg == NoAnswerMessage || msg == DamagedMessage {
		return msg
	}
	if len(reps) > 0 {
		var codes []string
		for _, r := range reps {
			if r.ErrorCode != "" && !slices.Contains(codes, r.ErrorCode) {
				codes = append(codes, r.ErrorCode)
			}
		}
		if len(codes) > 0 {
			return "rejected by central: " + strings.Join(codes, ", ")
		}
	}
	for _, own := range []*regexp.Regexp{hubBlocked, hubNotPersisted, hubCentralStatus} {
		if own.MatchString(msg) {
			return msg
		}
	}
	return "rejected by central"
}

// A save the hub refuses itself, its author having been unable to log in online for a
// week after central stopped accepting their token (sync, loginWait): its error code
// groups such refusals for a resend as another user, and its message leaves the hub.
const (
	NoLoginCode    = "NO_LOGIN"
	NoLoginMessage = "author could not log in online for 7 days after central stopped accepting their token (disabled, deleted or token expired)"
	// A save central never answered for a day while it answered other requests (sync,
	// noAnswer), and one whose data the hub's disk damaged.
	NoAnswerCode    = "NO_ANSWER"
	NoAnswerMessage = "central gave no answer to this save for a day, while it answered other requests"
	DamagedCode     = "DAMAGED"
	DamagedMessage  = "the save is damaged on the hub's disk and cannot be sent"
)

var (
	hubBlocked       = regexp.MustCompile(`^blocked by [A-Za-z][A-Za-z0-9]{10}$`)
	hubNotPersisted  = regexp.MustCompile(`^not persisted by central$`)
	hubCentralStatus = regexp.MustCompile(`^central returned [0-9]{3}( \(E[0-9]{4}\))?$`)
)

const uidChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// NewUID returns a random DHIS2-style UID (a letter followed by 10 alphanumerics).
func NewUID() string {
	out := make([]byte, 0, 11)
	b := make([]byte, 16)
	for len(out) < 11 {
		rand.Read(b)
		for _, c := range b {
			// Rejection sampling: 248 = 4*62 keeps every character equally likely.
			if c >= 248 || (len(out) == 0 && c%62 >= 52) || len(out) == 11 {
				continue
			}
			out = append(out, uidChars[c%62])
		}
	}
	return string(out)
}

// AssignUIDs gives every object in a nested or flat payload that has no UID a new one,
// and every note, as central does. Capture's registration payload has no enrollment UID.
func AssignUIDs(payload M) { AssignUIDsWith(payload, NewUID) }

// AssignUIDsWith is AssignUIDs with the UIDs from next.
func AssignUIDsWith(payload M, next func() string) {
	eachObject(payload, func(m M, key string) {
		if Str(m, key) == "" {
			m[key] = next()
		}
		for _, n := range list(m, "notes") {
			if Str(n, "note") == "" {
				n["note"] = next()
			}
		}
	})
}

// StripHubOwned removes from every object of a client's payload the fields the hub
// keeps itself: the deleted and stub marks, which decide what is listed, and the
// times and authors central sets (review R-02), and the program owners, which only
// central decides: taken from a client they could make another facility's enrollment
// stay on the hub. Each object gets now, the hub's time
// of the save in central's zone, as its updatedAt, as an offline save does
// (Importer.newObj): the copy always has a time until the next pull brings central's.
func StripHubOwned(payload M, now string) {
	eachObject(payload, func(m M, _ string) {
		for _, k := range []string{"deleted", "hubStub", "createdAt", "createdBy", "updatedBy", "programOwners"} {
			delete(m, k)
		}
		m["updatedAt"] = now
	})
}

// eachObject calls f with every object of a nested or flat payload and the name of
// its UID field.
func eachObject(payload M, f func(m M, key string)) {
	var walk func(m M, key string)
	walk = func(m M, key string) {
		f(m, key)
		for _, e := range list(m, "enrollments") {
			walk(e, "enrollment")
		}
		for _, e := range list(m, "events") {
			walk(e, "event")
		}
		for _, r := range list(m, "relationships") {
			f(r, "relationship")
		}
	}
	for coll, key := range map[string]string{"trackedEntities": "trackedEntity", "enrollments": "enrollment", "events": "event"} {
		for _, o := range list(payload, coll) {
			walk(o, key)
		}
	}
	for _, r := range list(payload, "relationships") {
		f(r, "relationship")
	}
}

// StubOf is what the hub keeps of an enrollment pruned by retention: enough for the
// enrol-once check (E1016), nothing a person entered.
func StubOf(e M) M {
	out := M{"hubStub": true}
	for _, k := range []string{"enrollment", "trackedEntity", "program", "orgUnit", "status", "enrolledAt", "createdAt", "updatedAt"} {
		if v, ok := e[k]; ok {
			out[k] = v
		}
	}
	return out
}
