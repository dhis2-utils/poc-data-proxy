package core

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/config"
	"github.com/dhis2/facility-hub/internal/hubaccount"
	"github.com/dhis2/facility-hub/internal/hubcrypto"
	"github.com/dhis2/facility-hub/internal/store"
)

// An approved hub takes an instruction only with a valid code for itself, no older
// than the last one it took of that kind (review R-07); it lists what it ignored.
func TestSignedInstructions(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dk, _ := hubcrypto.NewKey()
	if err := st.SetDK(dk); err != nil {
		t.Fatal(err)
	}
	st.SetMeta(MetaHubID, "hub-a")
	h := New(config.Default(), "test", st)
	key, other := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	const kind = "facility-hub-admin/central-move"
	sign := func(keys map[string][]byte, obj, issued string) json.RawMessage {
		b, err := hubaccount.Sign(keys, kind, json.RawMessage(obj), issued)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	move := `{"url":"https://new.example.org"}`
	valid := sign(map[string][]byte{"hub-a": key, "hub-b": other}, move, "2026-11-11T10:00:00.000Z")

	if err := h.SaveRuntime(&Runtime{}); err != nil {
		t.Fatal(err)
	}
	if h.Signed(kind, valid) || len(h.Unsigned()) != 0 {
		t.Fatal("a hub without a move key took a signed instruction, or listed it")
	}
	h.UpdateRuntime(func(rt *Runtime) { rt.MoveKey = key })

	forged := bytes.Replace(valid, []byte("new.example.org"), []byte("evil.example.org"), 1)
	for name, obj := range map[string]json.RawMessage{
		"unsigned":                          json.RawMessage(move),
		"forged":                            forged,
		"for other hubs":                    sign(map[string][]byte{"hub-b": other}, move, "2026-11-11T10:00:00.000Z"),
		"with a code made with another key": sign(map[string][]byte{"hub-a": other}, move, "2026-11-11T10:00:00.000Z"),
		"of another kind": func() json.RawMessage {
			b, _ := hubaccount.Sign(map[string][]byte{"hub-a": key}, "facility-hub-admin/release", json.RawMessage(move), "2026-11-11T10:00:00.000Z")
			return b
		}(),
		"without issued": json.RawMessage(bytes.Replace(valid, []byte(`"issued":"2026-11-11T10:00:00.000Z"`), []byte(`"issued":""`), 1)),
	} {
		if h.Signed(kind, obj) {
			t.Errorf("%s: taken", name)
		}
		if !slices.Equal(h.Unsigned(), []string{kind}) {
			t.Errorf("%s: listed %v", name, h.Unsigned())
		}
	}
	if !h.Signed(kind, valid) || len(h.Unsigned()) != 0 {
		t.Fatalf("a valid instruction was not taken (listed %v)", h.Unsigned())
	}
	if !h.Signed(kind, valid) {
		t.Error("the same instruction read again was not taken")
	}
	newer := sign(map[string][]byte{"hub-a": key}, `{"url":""}`, "2026-11-11T11:00:00.000Z")
	if !h.Signed(kind, newer) {
		t.Error("a newer instruction was not taken")
	}
	if h.Signed(kind, valid) {
		t.Error("an older instruction, replayed, was taken")
	}
}

// An instruction dated ahead of central's clock, by a manager's computer that runs
// fast, is not taken before its time: it made every later instruction look like a
// replay until then (review O-31). Central's clock counts, not the hub's.
func TestInstructionDatedAheadOfCentral(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dk, _ := hubcrypto.NewKey()
	if err := st.SetDK(dk); err != nil {
		t.Fatal(err)
	}
	st.SetMeta(MetaHubID, "hub-a")
	h := New(config.Default(), "test", st)
	key := bytes.Repeat([]byte{1}, 32)
	if err := h.SaveRuntime(&Runtime{MoveKey: key}); err != nil {
		t.Fatal(err)
	}
	const kind = "facility-hub-admin/release"
	for name, hubAhead := range map[string]time.Duration{"hub on time": 0, "hub a day ahead": 24 * time.Hour, "hub a year behind": -365 * 24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			now := time.Now().Add(-hubAhead) // central's clock
			h.noteCentralDate(now)
			st.SetMeta(metaAccepted+kind, "")
			sign := func(obj string, at time.Time) json.RawMessage {
				b, err := hubaccount.Sign(map[string][]byte{"hub-a": key}, kind, json.RawMessage(obj), at.UTC().Format(time.RFC3339Nano))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			fast := sign(`{"version":"9.9.9","percent":100}`, now.Add(3*time.Hour))
			if h.Signed(kind, fast) {
				t.Error("an instruction dated three hours ahead was taken")
			}
			if !slices.Equal(h.Unsigned(), []string{kind}) || st.Meta(metaAccepted+kind) != "" {
				t.Errorf("ignored: listed %v, last taken %q; want it listed and nothing taken", h.Unsigned(), st.Meta(metaAccepted+kind))
			}
			stop := sign(`{"version":"9.9.9","percent":0}`, now)
			if !h.Signed(kind, stop) || len(h.Unsigned()) != 0 {
				t.Error("the next manager's instruction, dated right, was not taken")
			}
			if !h.Signed(kind, sign(`{"version":"9.9.9","percent":10}`, now.Add(2*time.Minute))) {
				t.Error("an instruction from a computer two minutes fast was not taken")
			}
			// The bounds the Facility Hub app keeps to (apps/facility-hub/src/hubs/
			// adminEntry.ts, issuedAhead): five minutes ahead is taken, and so is the app's
			// next instruction, dated just after it.
			if !h.Signed(kind, sign(`{"version":"9.9.9","percent":20}`, now.Add(5*time.Minute))) {
				t.Error("an instruction dated five minutes ahead was not taken")
			}
			if h.Signed(kind, sign(`{"version":"9.9.9","percent":50}`, now.Add(6*time.Minute))) {
				t.Error("an instruction dated six minutes ahead was taken")
			}
			h.noteCentralDate(now.Add(time.Second))
			if !h.Signed(kind, sign(`{"version":"9.9.9","percent":0}`, now.Add(5*time.Minute+time.Millisecond))) {
				t.Error("the app's next instruction, dated just after one five minutes ahead, was not taken")
			}
			if h.Signed(kind, stop) {
				t.Error("an older instruction, replayed, was taken")
			}
			// A release that did not check took one dated ahead: it blocks nothing now.
			st.SetMeta(metaAccepted+kind, now.Add(365*24*time.Hour).UTC().Format(time.RFC3339Nano))
			if h.Signed(kind, fast) || !h.Signed(kind, stop) || h.Signed(kind, sign(`{}`, now.Add(-time.Minute))) {
				t.Error("after an instruction dated a year ahead was taken by an earlier release: want the right one taken, and no replay of an older one after it")
			}
			// Its time comes: the refused instruction is taken.
			h.noteCentralDate(now.Add(3 * time.Hour))
			if !h.Signed(kind, fast) {
				t.Error("the instruction was not taken once its time came")
			}
		})
	}
}
