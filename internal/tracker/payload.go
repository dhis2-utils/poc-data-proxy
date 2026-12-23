package tracker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/store"
)

// ParsePayload reads a client's tracker import body. It refuses, for the whole request
// (400, as central's reader does), a field of a type central cannot read: stored, it
// was served to every client, and central refused the save at the push, long after it
// was confirmed (review R-02, O-37). What central reads into another type is converted
// here, so the hub's copy and the push hold the same: a value sent as a number or
// boolean becomes text as it was written ("1000000", not 1e+06). Messages name the
// field, never its value. The points of a geometry and the ends of a relationship are
// not read here.
func ParsePayload(body []byte) (M, *APIError) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // a long identifier sent as a number keeps its digits
	var payload M
	if err := dec.Decode(&payload); err != nil {
		return nil, badRequest("Invalid JSON payload: %s", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, badRequest("Invalid JSON payload: more after the object")
	}
	// A number too large for a float64 (1e999) would fail the push, which reads the
	// stored save without UseNumber, and take every record of the save with it.
	var plain M
	if json.Unmarshal(body, &plain) != nil {
		return nil, badRequest("Invalid JSON payload: a number is too large")
	}
	for _, c := range []struct{ list, kind string }{{"trackedEntities", store.KindTrackedEntity},
		{"enrollments", store.KindEnrollment}, {"events", store.KindEvent}, {"relationships", store.KindRelationship}} {
		if err := readList(payload, c.list, c.kind, ""); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

// fieldType is how central reads a field of a tracker payload.
type fieldType int

const (
	typeText     fieldType = iota // a string; central takes a number or boolean as its text
	typeFlag                      // a boolean; central also takes "true" and "false"
	typeDate                      // a date, as text
	typeStatus                    // one of statuses
	typeObject                    // a JSON object
	typeUser                      // a user, an object read as payloadFields["user"]
	typeGeometry                  // a GeoJSON geometry
	typeList                      // a list of objects, read as listKinds says
)

// payloadFields are the fields central's import reads, by kind (its tracker view
// classes, 2.42.7.1 and 2.43.3). Others it ignores, and so does this.
var payloadFields = map[string]map[string]fieldType{}

// listKinds are the kinds of the objects in a payload's lists.
var listKinds = map[string]string{"enrollments": store.KindEnrollment, "events": store.KindEvent,
	"relationships": store.KindRelationship, "attributes": "value", "dataValues": "value", "notes": "note"}

var statuses = map[string][]string{
	store.KindEnrollment: {"ACTIVE", "COMPLETED", "CANCELLED"},
	store.KindEvent:      {"ACTIVE", "COMPLETED", "VISITED", "SCHEDULE", "OVERDUE", "SKIPPED"},
}

func init() {
	for kind, byType := range map[string]map[fieldType]string{
		store.KindTrackedEntity: {
			typeText:     "trackedEntity trackedEntityType orgUnit storedBy",
			typeFlag:     "inactive deleted potentialDuplicate",
			typeDate:     "createdAt createdAtClient updatedAt updatedAtClient",
			typeUser:     "createdBy updatedBy",
			typeGeometry: "geometry",
			typeList:     "attributes enrollments relationships",
		},
		store.KindEnrollment: {
			typeText:     "enrollment trackedEntity program orgUnit storedBy completedBy attributeOptionCombo",
			typeFlag:     "followUp deleted",
			typeDate:     "createdAt createdAtClient updatedAt updatedAtClient enrolledAt occurredAt completedAt",
			typeStatus:   "status",
			typeUser:     "createdBy updatedBy",
			typeGeometry: "geometry",
			typeList:     "attributes events relationships notes",
		},
		store.KindEvent: {
			typeText: "event program programStage enrollment trackedEntity orgUnit storedBy completedBy" +
				" attributeOptionCombo attributeCategoryOptions",
			typeFlag:     "followUp deleted",
			typeDate:     "createdAt createdAtClient updatedAt updatedAtClient occurredAt scheduledAt completedAt",
			typeStatus:   "status",
			typeUser:     "createdBy updatedBy assignedUser",
			typeGeometry: "geometry",
			typeList:     "dataValues relationships notes",
		},
		store.KindRelationship: {
			typeText:   "relationship relationshipType relationshipName",
			typeFlag:   "bidirectional deleted",
			typeDate:   "createdAt createdAtClient updatedAt",
			typeObject: "from to",
		},
		"value": {
			typeText: "attribute dataElement value storedBy",
			typeFlag: "providedElsewhere",
			typeDate: "createdAt updatedAt",
			typeUser: "createdBy updatedBy",
		},
		"note": {
			typeText: "note value storedBy",
			typeDate: "storedAt",
			typeUser: "createdBy",
		},
		"user": {typeText: "uid username firstName surname displayName"},
	} {
		payloadFields[kind] = map[string]fieldType{}
		for t, names := range byType {
			for _, n := range strings.Fields(names) {
				payloadFields[kind][n] = t
			}
		}
	}
}

// readList reads m's list of objects of this kind; at is where m is, for messages.
func readList(m M, name, kind, at string) *APIError {
	if m[name] == nil {
		return nil
	}
	arr, ok := m[name].([]any)
	if !ok {
		return badRequest("Invalid JSON payload: %s%s is not a list", at, name)
	}
	for i, x := range arr {
		o, ok := x.(M)
		if !ok {
			return badRequest("Invalid JSON payload: %s%s[%d] is not an object", at, name, i)
		}
		if err := readObject(o, kind, fmt.Sprintf("%s%s[%d].", at, name, i)); err != nil {
			return err
		}
	}
	return nil
}

// centralDates are the date forms central's reader takes, besides digits only
// (DateUtils, 2.42.7.1 and 2.43.3), as layouts: one digit for a month, day, hour,
// minute or second will do, and a fraction may follow the seconds.
var centralDates = func() []string {
	out := []string{"2006-1-2", "2006-1"}
	for _, zone := range []string{"Z07:00", "Z0700", "Z07"} {
		for _, clock := range []string{"15:4:5", "15:4", "15"} {
			out = append(out, "2006-1-2T"+clock+zone)
		}
		out = append(out, "2006-1-2 15:4:5"+zone)
	}
	return append(out, "2006-1-2T15:4:5", "2006-1-2T15:4", "2006-1-2T15")
}()

// wrongFraction matches the fractions of a second time.Parse takes and central does not:
// after a comma, of over nine digits (six without a zone), or in the form with a space.
var wrongFraction = regexp.MustCompile(`,|\.[0-9]{10}|\.[0-9]{7,}$| .*\.`)

// centralReadsDate reports whether central's reader takes all of s as a date.
func centralReadsDate(s string) bool {
	if _, err := strconv.ParseInt(s, 10, 64); err == nil && strings.Trim(s, "0123456789") == "" {
		return true // a day (yyyyMMdd), a year or epoch milliseconds
	}
	s = strings.ToUpper(s) // "t" and "z" will do
	return !wrongFraction.MatchString(s) && slices.ContainsFunc(centralDates, func(layout string) bool {
		_, err := time.Parse(layout, s)
		return err == nil
	})
}

func readObject(o M, kind, at string) *APIError {
	for f, v := range o {
		t, known := payloadFields[kind][f]
		if !known || v == nil {
			continue
		}
		s, isText := v.(string)
		if strings.ContainsRune(s, 0) {
			// Central's database cannot store it, so the push could never succeed.
			return badRequest("Invalid JSON payload: %s%s contains a NUL character", at, f)
		}
		switch t {
		case typeText:
			if !isText {
				if s = valueText(v); s == "" {
					return badRequest("Invalid JSON payload: %s%s is not text", at, f)
				}
				o[f] = s
			}
		case typeFlag:
			if _, ok := v.(bool); ok {
				continue
			}
			if !isText || (s != "" && !strings.EqualFold(s, "true") && !strings.EqualFold(s, "false")) {
				return badRequest("Invalid JSON payload: %s%s is not a boolean", at, f)
			}
			o[f] = strings.EqualFold(s, "true")
		case typeDate:
			if !isText || (s != "" && !centralReadsDate(s)) {
				return badRequest("Invalid JSON payload: %s%s is not a date", at, f)
			}
		case typeStatus:
			if !isText || (s != "" && !slices.Contains(statuses[kind], s)) {
				return badRequest("Invalid JSON payload: %s%s is not one of %s", at, f, strings.Join(statuses[kind], ", "))
			}
		case typeObject, typeUser, typeGeometry:
			o, ok := v.(M)
			if !ok {
				return badRequest("Invalid JSON payload: %s%s is not an object", at, f)
			}
			var err *APIError
			switch t {
			case typeUser:
				err = readObject(o, "user", at+f+".")
			case typeGeometry:
				err = readGeometry(o, at+f+".")
			}
			if err != nil {
				return err
			}
		case typeList:
			if err := readList(o, f, listKinds[f], at); err != nil {
				return err
			}
		}
	}
	return nil
}

// readGeometry checks that a geometry has a type and its list of points or, for a
// collection, of geometries.
func readGeometry(g M, at string) *APIError {
	kind, _ := g["type"].(string)
	if kind == "" || strings.ContainsRune(kind, 0) {
		return badRequest("Invalid JSON payload: %stype is not text", at)
	}
	points := "coordinates"
	if kind == "GeometryCollection" {
		points = "geometries"
	}
	if _, ok := g[points].([]any); !ok {
		return badRequest("Invalid JSON payload: %s%s is not a list", at, points)
	}
	return nil
}
