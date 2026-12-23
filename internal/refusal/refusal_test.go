package refusal

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/aggregate"
	"github.com/dhis2/facility-hub/internal/hubcrypto"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

func newRefusals(t *testing.T) (*Refusals, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	return New(s, tracker.NewStoreIndex(s), func() *time.Location { return time.UTC }), s
}

func put(t *testing.T, s *store.Store, slot int64, o *store.Object) {
	t.Helper()
	b := []byte(`{}`)
	if o.Kind == store.KindRelationship {
		end := func(uid string) tracker.M { return tracker.M{"trackedEntity": tracker.M{"trackedEntity": uid}} }
		b, _ = json.Marshal(tracker.M{"from": end(o.RelFrom), "to": end(o.RelTo)})
	}
	o.Origin, o.Slot, o.Slim, o.Payload = store.OriginLocal, slot, b, b
	if o.SyncState == "" {
		o.SyncState = store.SyncPending
	}
	if err := s.PutObject(s.DB(), o); err != nil {
		t.Fatal(err)
	}
}

// What the module writes reads back the same, and issues written before it (as maps,
// by push, aggregate and notes) read as the reasons they were.
func TestReasonsReadBack(t *testing.T) {
	v := "12"
	ed := &aggregate.Edit{DataElement: "DeAbcdefghi", COC: "CocAbcdefgh", Value: &v, By: "nurse_a", At: "2026-11-30T10:00:00.000"}
	for name, c := range map[string]struct {
		why  Reason
		old  string // the same reason as stored before the module
		want string // Text()
	}{
		"blocked": {Blocked("TeAbcdefghi"), `{"message":"blocked by TeAbcdefghi","errorReports":[]}`, "blocked by TeAbcdefghi"},
		"central": {Reason{Message: "Non-unique", Reports: []tracker.ErrorReport{{ErrorCode: "E1064", Message: "Non-unique",
			TrackerType: "TRACKED_ENTITY", UID: "TeAbcdefghi"}}},
			`{"message":"Non-unique","errorReports":[{"message":"Non-unique","errorCode":"E1064","trackerType":"TRACKED_ENTITY","uid":"TeAbcdefghi"}]}`,
			"Non-unique"},
		"aggregate": {func() Reason { r := Refused("E7633", "Value not valid"); r.Edit = ed; return r }(),
			`{"message":"Value not valid","errorReports":[{"errorCode":"E7633","message":"Value not valid"}],"edit":{"op":"","form":{},"de":"DeAbcdefghi","co":"CocAbcdefgh","value":"12","by":"nurse_a","at":"2026-11-30T10:00:00.000"}}`,
			"Value not valid"},
		"note": {func() Reason { r := Refused("404", "gone"); r.Note = tracker.M{"value": "seen"}; return r }(),
			`{"message":"gone","errorReports":[{"errorCode":"404","message":"gone"}],"note":{"value":"seen"}}`, "gone"},
	} {
		for _, b := range [][]byte{c.why.encode(), []byte(c.old)} {
			got := decode(b)
			if got.Text() != c.want || got.BlockedBy != c.why.BlockedBy || !slices.EqualFunc(got.Reports, c.why.Reports,
				func(a, b tracker.ErrorReport) bool { return a == b }) {
				t.Errorf("%s: %s reads as %+v", name, b, got)
			}
			if (got.Edit == nil) != (c.why.Edit == nil) || (got.Edit != nil && *got.Edit.Value != v) || (got.Note == nil) != (c.why.Note == nil) {
				t.Errorf("%s: %s: edit %+v, note %v", name, b, got.Edit, got.Note)
			}
		}
	}
	if c := Blocked("x").Codes(); !c["none"] || len(c) != 1 {
		t.Errorf("a blocked change's codes: %v", c)
	}
}

// One rule for what waits for a refused person: their enrollment and its event, and a
// relationship with the person or the event at one end. A Resend of the person takes
// everything that waits, and a fix of the person releases it.
func TestWhatWaitsForARefusedPerson(t *testing.T) {
	r, s := newRefusals(t)
	const te, en, ev, rel, other, relOther = "TeRefused01", "EnBlocked01", "EvBlocked01", "RlBlocked01", "TeAccepted1", "RlOtherEnd1"
	put(t, s, 1, &store.Object{UID: te, Kind: store.KindTrackedEntity})
	put(t, s, 2, &store.Object{UID: en, Kind: store.KindEnrollment, TE: te})
	put(t, s, 3, &store.Object{UID: ev, Kind: store.KindEvent, TE: te, Enrollment: en})
	put(t, s, 4, &store.Object{UID: other, Kind: store.KindTrackedEntity, SyncState: store.SyncSynced})
	put(t, s, 5, &store.Object{UID: rel, Kind: store.KindRelationship, RelFrom: other, RelTo: te})
	put(t, s, 6, &store.Object{UID: relOther, Kind: store.KindRelationship, RelFrom: ev, RelTo: other})

	refuse := func(seq int64, it *tracker.Item, why Reason) {
		t.Helper()
		if err := r.Refuse(seq, it, 1, why, ""); err != nil {
			t.Fatal(err)
		}
	}
	refuse(1, &tracker.Item{UID: te, Kind: store.KindTrackedEntity}, Reason{Message: "Non-unique",
		Reports: []tracker.ErrorReport{{ErrorCode: "E1064"}}})
	for _, it := range []*tracker.Item{{UID: en, Kind: store.KindEnrollment, TE: te}, {UID: ev, Kind: store.KindEvent, Enrollment: en},
		{UID: rel, Kind: store.KindRelationship, From: tracker.Ref{UID: other}, To: tracker.Ref{UID: te}},
		{UID: relOther, Kind: store.KindRelationship, From: tracker.Ref{UID: ev}, To: tracker.Ref{UID: other}}} {
		by := r.BlockerOf(it, nil, nil)
		if by == "" {
			t.Fatalf("%s is not blocked", it.UID)
		}
		refuse(1, it, Blocked(by))
	}

	open, err := r.Open()
	if err != nil {
		t.Fatal(err)
	}
	var picked []string
	for _, f := range open.With(func(f *Refusal) bool { return f.Object == te }) {
		picked = append(picked, f.Object)
	}
	slices.Sort(picked)
	if want := []string{en, ev, rel, relOther, te}; !slices.Equal(picked, want) {
		t.Errorf("a Resend of the person takes %v, want %v", picked, want)
	}

	// An older refusal of the event, for a reason of its own, does not wait.
	if _, err := s.DB().Exec(`INSERT INTO outbox(seq, user_id, payload_enc, created_at, state) VALUES(7,1,x'00','2026-11-01T00:00:00Z','rejected')`); err != nil {
		t.Fatal(err)
	}
	refuse(7, &tracker.Item{UID: ev, Kind: store.KindEvent}, Refused("E1095", "No stage access"))
	// Central's own answer for what it refuses with an end of a relationship.
	refuse(1, &tracker.Item{UID: rel, Kind: store.KindRelationship}, Refused("E5000", "referenced by it cannot be persisted"))

	fs, err := r.Waiting(map[string]bool{te: true})
	if err != nil {
		t.Fatal(err)
	}
	var waiting []string
	for _, f := range fs {
		if f.OutboxSeq != 1 {
			t.Errorf("the refusal of save %d does not wait for the person", f.OutboxSeq)
		}
		waiting = append(waiting, f.Object)
	}
	slices.Sort(waiting)
	if want := []string{en, ev, rel, relOther}; !slices.Equal(waiting, want) {
		t.Errorf("waiting for the fixed person: %v, want %v", waiting, want)
	}
	if _, err := r.Resend(fs, 0); err != nil {
		t.Fatal(err)
	}
	for _, uid := range waiting {
		if o, _ := s.GetObject(uid); o.SyncState != store.SyncPending {
			t.Errorf("%s released: %s", uid, o.SyncState)
		}
	}
}

// The issue rows are the module's: no code outside it and the store reads or writes
// them, so what a refusal means is decided in one place.
func TestOnlyThisModuleReadsIssues(t *testing.T) {
	banned := []string{"AddIssue", "RejectObject", "Issues", "UnresolvedIssues", "OpenIssuesOf", "OpenIssueObjectsOf",
		"RecordHasRejected", "ResolvedIssues", "DeleteIssue", "RefusedAt", "ReportIssuesAgain", "MarkIssueReported", "CountIssues",
		"Requeue", "DiscardOutbox", "AcceptObject", "SavesOf", "LastRefusal"}
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == "notes" || strings.HasPrefix(n, ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		slash := filepath.ToSlash(path)
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
			strings.Contains(slash, "internal/store/") || strings.Contains(slash, "internal/refusal/") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == "store" && sel.Sel.Name == "Issue" {
				t.Errorf("%s uses store.Issue: read refusals through internal/refusal", slash)
			}
			if slices.Contains(banned, sel.Sel.Name) {
				t.Errorf("%s calls %s: refusals go through internal/refusal", slash, sel.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A save covers a refused one when it sets every field that one holds, whatever the
// values; what names the record or says who wrote it when does not count (review O-06).
func TestCoversFields(t *testing.T) {
	const old = `{"trackedEntity":"TeAbcdefghi","updatedAt":"2026-11-01","attributes":[{"attribute":"first","value":"A"}]}`
	for name, c := range map[string]struct {
		save, old string
		want      bool
	}{
		"same field":       {`{"attributes":[{"attribute":"first","value":"B"}]}`, old, true},
		"more fields":      {`{"attributes":[{"attribute":"first"},{"attribute":"last","value":"B"}]}`, old, true},
		"another field":    {`{"attributes":[{"attribute":"last","value":"B"}]}`, old, false},
		"no attributes":    {`{"geometry":{}}`, old, false},
		"status missing":   {`{"dataValues":[{"dataElement":"de","value":"1"}]}`, `{"status":"COMPLETED","dataValues":[{"dataElement":"de"}]}`, false},
		"status there":     {`{"status":"ACTIVE","dataValues":[{"dataElement":"de","value":"1"}]}`, `{"status":"COMPLETED","dataValues":[{"dataElement":"de"}]}`, true},
		"note missing":     {`{"status":"ACTIVE"}`, `{"status":"ACTIVE","notes":[{"note":"n1","value":"x"}]}`, false},
		"entry without id": {`{"attributes":[{"attribute":"first"}]}`, `{"attributes":[{"value":"A"}]}`, false},
	} {
		var save, old tracker.M
		if json.Unmarshal([]byte(c.save), &save) != nil || json.Unmarshal([]byte(c.old), &old) != nil {
			t.Fatal(name)
		}
		if got := !Enters(Without(old, save)); got != c.want {
			t.Errorf("%s: covered %v, want %v", name, got, c.want)
		}
	}
}
