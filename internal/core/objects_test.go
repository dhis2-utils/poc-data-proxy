package core

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/dhis2/facility-hub/internal/tracker"
)

func object(t *testing.T, s string) tracker.M {
	t.Helper()
	var m tracker.M
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// What an online read's fields list left half told does not reach the hub's copy
// (review O-37); what it tells whole does.
func TestWiden(t *testing.T) {
	const held = `{"status":"ACTIVE","geometry":{"type":"Point","coordinates":[1,2]},"assignedUser":{"uid":"u1","username":"ama"},
		"dataValues":[{"dataElement":"A","value":"1","createdAt":"t"},{"dataElement":"B","value":"2","createdAt":"t"}]}`
	for _, c := range []struct{ name, held, answer, want string }{
		{"names only, one of them new", held, `{"dataValues":[{"dataElement":"A"},{"dataElement":"C"}]}`,
			`{"dataValues":[{"dataElement":"A","value":"1","createdAt":"t"}]}`},
		{"values without names", held, `{"dataValues":[{"value":"1"}]}`, `{}`},
		{"a count", held, `{"dataValues":2,"status":"COMPLETED"}`, `{"status":"COMPLETED"}`},
		{"one value the same, one changed", held, `{"dataValues":[{"dataElement":"A","value":"1"},{"dataElement":"B","value":"3"}]}`,
			`{"dataValues":[{"dataElement":"A","value":"1","createdAt":"t"},{"dataElement":"B","value":"3"}]}`},
		{"all values cleared", held, `{"dataValues":[]}`, `{"dataValues":[]}`},
		{"part of a nested object", held, `{"geometry":{"type":"Point"},"assignedUser":{"username":"ama"}}`,
			`{"geometry":{"type":"Point","coordinates":[1,2]},"assignedUser":{"uid":"u1","username":"ama"}}`},
		{"a name in another language, without the value", `{"attributes":[{"attribute":"A","value":"1","displayName":"Name"}]}`,
			`{"attributes":[{"attribute":"A","displayName":"Nom"}]}`, `{"attributes":[{"attribute":"A","value":"1","displayName":"Name"}]}`},
		{"a newer time, without the value", held, `{"dataValues":[{"dataElement":"A","updatedAt":"t2"},{"dataElement":"B","updatedAt":"t2"}]}`,
			`{"dataValues":[{"dataElement":"A","value":"1","createdAt":"t"},{"dataElement":"B","value":"2","createdAt":"t"}]}`},
		{"a value told as none", held, `{"dataValues":[{"dataElement":"A","value":null},{"dataElement":"B"}]}`,
			`{"dataValues":[{"dataElement":"B","value":"2","createdAt":"t"}]}`},
		{"part of another nested object", held, `{"geometry":{"type":"Polygon"},"assignedUser":{"username":"kofi"}}`,
			`{"geometry":{"type":"Point","coordinates":[1,2]},"assignedUser":{"uid":"u1","username":"ama"}}`},
		{"part of a nested object the hub does not hold", `{"status":"ACTIVE"}`, `{"geometry":{"type":"Point"},"assignedUser":{"username":"ama"}}`, `{}`},
		{"another nested object", held, `{"assignedUser":{"uid":"u2"}}`, `{"assignedUser":{"uid":"u2"}}`},
		{"an object the hub does not hold", `null`, `{"attributes":[{"attribute":"A"},{"attribute":"B","value":"2"}],"programOwners":[{"orgUnit":"x"}]}`,
			`{"attributes":[{"attribute":"B","value":"2"}]}`},
	} {
		if got := widen(object(t, c.held), object(t, c.answer)); !reflect.DeepEqual(got, object(t, c.want)) {
			t.Errorf("%s: %v, want %s", c.name, got, c.want)
		}
	}
}

// A program's owner goes only when the answer to a question about that program leaves
// it out (review O-02).
func TestMergeOwners(t *testing.T) {
	const held = `[{"program":"P","orgUnit":"here"},{"program":"Q","orgUnit":"here"}]`
	for _, c := range []struct {
		name, held, answer, want string
		a                        Answer
	}{
		{"the program asked for", held, `[{"program":"Q","orgUnit":"there"}]`,
			`[{"program":"P","orgUnit":"here"},{"program":"Q","orgUnit":"there"}]`, Answer{From: Pulled, Program: "Q"}},
		{"a new one", held, `[{"program":"R","orgUnit":"here"}]`,
			`[{"program":"P","orgUnit":"here"},{"program":"Q","orgUnit":"here"},{"program":"R","orgUnit":"here"}]`, Answer{From: Read, Program: "R"}},
		{"no owner in the program asked for", held, `[]`, `[{"program":"Q","orgUnit":"here"}]`, Answer{From: Read, Program: "P"}},
		{"no program asked for", held, `[]`, held, Answer{From: Read}},
		{"nothing held", `null`, `[{"program":"P","orgUnit":"here"}]`, `[{"program":"P","orgUnit":"here"}]`, Answer{From: Pulled, Program: "P"}},
	} {
		list := func(s string) []any { l, _ := object(t, `{"l":`+s+`}`)["l"].([]any); return l }
		u := &upsert{a: c.a}
		if got := u.mergeOwners(list(c.held), list(c.answer)); !reflect.DeepEqual(got, list(c.want)) {
			t.Errorf("%s: %v, want %s", c.name, got, c.want)
		}
	}
}

// A narrow programOwners says nothing about who owns the person: taking a program
// without its org unit for "no owner known" kept, for offline use, what a user had read
// by breaking the glass.
func TestAnswerOwnersNeedsBoth(t *testing.T) {
	items := tracker.Flatten(object(t, `{"trackedEntities":[{"trackedEntity":"PersonAAAA1",
		"programOwners":[{"program":"P"},{"orgUnit":"here"},{"program":"Q","orgUnit":"there"}]}]}`))
	if got := answerOwners(items); !reflect.DeepEqual(got, map[string]string{"PersonAAAA1|Q": "there"}) {
		t.Errorf("owners %v", got)
	}
}
