package tracker

import (
	"encoding/json"
	"strings"
	"testing"
)

// A field of a type central cannot read is refused for the whole request, naming the
// field and not its value (reviews R-02 and O-37); what central converts is converted.
func TestParsePayloadTypes(t *testing.T) {
	for _, c := range []struct{ body, bad string }{
		{`{"trackedEntities":{"a":1}}`, "trackedEntities"},
		{`{"trackedEntities":[1]}`, "trackedEntities[0]"},
		{`{"trackedEntities":[{"attributes":{"a":1}}]}`, "trackedEntities[0].attributes"},
		{`{"trackedEntities":[{"attributes":[{"attribute":"AtInputNam1","value":{"secret":[1]}}]}]}`, "trackedEntities[0].attributes[0].value"},
		{`{"trackedEntities":[{"attributes":[{"value":"secret\u0000"}]}]}`, "trackedEntities[0].attributes[0].value"},
		{`{"trackedEntities":[{"enrollments":"secret"}]}`, "trackedEntities[0].enrollments"},
		{`{"trackedEntities":[{"enrollments":[null]}]}`, "trackedEntities[0].enrollments[0]"},
		{`{"trackedEntities":[{"enrollments":[{"events":[{"status":{"a":1}}]}]}]}`, "trackedEntities[0].enrollments[0].events[0].status"},
		{`{"trackedEntities":[{"geometry":"secret"}]}`, "trackedEntities[0].geometry"},
		{`{"trackedEntities":[{"inactive":"secret"}]}`, "trackedEntities[0].inactive"},
		{`{"enrollments":[{"status":"VISITED"}]}`, "enrollments[0].status"},
		{`{"events":[{"dataValues":"secret"}]}`, "events[0].dataValues"},
		{`{"events":[{"dataValues":[1,null,"x",[],{}]}]}`, "events[0].dataValues[0]"},
		{`{"events":[{"notes":5}]}`, "events[0].notes"},
		{`{"events":[{"status":"secret"}]}`, "events[0].status"},
		{`{"events":[{"occurredAt":{"x":1}}]}`, "events[0].occurredAt"},
		{`{"events":[{"occurredAt":"secret"}]}`, "events[0].occurredAt"},
		{`{"events":[{"occurredAt":"2026-10-20\u0000"}]}`, "events[0].occurredAt"},
		{`{"events":[{"deleted":"secret"}]}`, "events[0].deleted"},
		{`{"events":[{"geometry":{"type":5,"coordinates":[1,2]}}]}`, "events[0].geometry.type"},
		{`{"events":[{"geometry":{"coordinates":[1,2]}}]}`, "events[0].geometry.type"},
		{`{"events":[{"geometry":{"type":"Point","coordinates":"secret"}}]}`, "events[0].geometry.coordinates"},
		{`{"events":[{"geometry":{"type":"GeometryCollection","geometries":{"a":1}}}]}`, "events[0].geometry.geometries"},
		{`{"events":[{"assignedUser":{"uid":{"secret":1}}}]}`, "events[0].assignedUser.uid"},
		{`{"events":[{"assignedUser":{"username":["secret"]}}]}`, "events[0].assignedUser.username"},
		{`{"events":[{"notes":[{"createdBy":{"surname":"secret\u0000"}}]}]}`, "events[0].notes[0].createdBy.surname"},
		// A number no float64 holds: the push could not read the save back.
		{`{"events":[{"geometry":{"type":"Point","coordinates":[1e999,2]}}]}`, "number"},
		{`{"events":[{"madeUp":{"a":[1e999]}}]}`, "number"},
		{`{"relationships":[{"from":"secret"}]}`, "relationships[0].from"},
		{`{"events":[]} {}`, "more after"},
		{`{"events":`, "Invalid JSON"},
		{`[]`, "Invalid JSON"},
	} {
		_, err := ParsePayload([]byte(c.body))
		if err == nil || err.Status != 400 || !strings.Contains(err.Message, c.bad) || strings.Contains(err.Message, "secret") {
			t.Errorf("%s: %v, want 400 naming %s", c.body, err, c.bad)
		}
	}
	p, err := ParsePayload([]byte(`{"events":[{"event":"EvPayload01","status":"SCHEDULE","followUp":"true","deleted":null,"occurredAt":"2026-10-07T08:30:00+0200",
		"scheduledAt":"","geometry":{"type":"Point","coordinates":[1.5,2]},"madeUp":[1],"dataValues":[{"dataElement":"DeInputAaa1","value":1000000},
		{"dataElement":"DeInputAaa2","value":12345678901234567890},{"dataElement":"DeInputAaa3","value":true},{"dataElement":"DeInputAaa4","value":null},
		{"dataElement":"DeInputAaa5","value":1.50}]}],"enrollments":null}`))
	if err != nil {
		t.Fatal(err)
	}
	ev := list(p, "events")[0]
	b, _ := json.Marshal(ev["dataValues"])
	want := `[{"dataElement":"DeInputAaa1","value":"1000000"},{"dataElement":"DeInputAaa2","value":"12345678901234567890"},` +
		`{"dataElement":"DeInputAaa3","value":"true"},{"dataElement":"DeInputAaa4","value":null},{"dataElement":"DeInputAaa5","value":"1.50"}]`
	if string(b) != want {
		t.Errorf("values %s\nwant %s", b, want)
	}
	if ev["followUp"] != true || ev["deleted"] != nil {
		t.Errorf("followUp %v, deleted %v", ev["followUp"], ev["deleted"])
	}
}

// A date is refused unless central's reader takes all of it (DateUtils and
// ParseInstantStdDeserializer, 2.42.7.1 and 2.43.3; review O-37).
func TestParsePayloadDates(t *testing.T) {
	for d, ok := range map[string]bool{
		"":                               true,
		"2026":                           true,
		"2026-10":                        true,
		"2026-10-20":                     true,
		"2026-1-5":                       true,
		"20261020":                       true,
		"1760918400000":                  true, // epoch milliseconds
		"2026-10-20T08":                  true,
		"2026-10-20T08Z":                 true,
		"2026-10-20T08:30":               true,
		"2026-10-20T08:30+0200":          true,
		"2026-10-20T08:30:15":            true,
		"2026-10-20T08:30:15Z":           true,
		"2026-10-20T08:30:15+02:00":      true,
		"2026-10-20T08:30:15.123":        true,
		"2026-10-20T08:30:15.123+0200":   true,
		"2026-10-20T08:30:15.123456789Z": true,
		"2026-10-20 08:30:15Z":           true,
		"2024-02-29":                     true,
		"2026-02-29":                     false,
		"2026-02-31":                     false,
		"2026-13":                        false,
		"2026-13-45":                     false,
		"2026-10-20 garbage":             false,
		"2026-10-20T08:30:15 garbage":    false,
		"2026-10xx":                      false,
		"2026-10-20T25:61:00":            false,
		"2026-10-20T08:30:15,5":          false,
		"2026-10-20 08:30:15":            false,
		"2026-10-20 08:30:15.123Z":       false,
		"2026-10-20T08:30:15.1234567":    false,
		"20/10/2026":                     false,
		"99999999999999999999999":        false,
	} {
		body, _ := json.Marshal(M{"events": []any{M{"event": "EvPayload01", "occurredAt": d}}})
		if _, err := ParsePayload(body); (err == nil) != ok {
			t.Errorf("%q: %v, want accepted=%v", d, err, ok)
		}
	}
}
