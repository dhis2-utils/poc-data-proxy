package store

import (
	"path/filepath"
	"testing"

	"github.com/dhis2/facility-hub/internal/hubcrypto"
)

// A refused object is marked rejected and gets its issue in one transaction: a crash
// between two separate writes left a rejected object with no issue, which nothing
// closes. Refused again after a resend, it keeps the one issue it has.
func TestRejectObjectWritesStateAndIssueTogether(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	o := &Object{UID: "EvRefused01", Kind: KindEvent, Origin: OriginCentral, SyncState: SyncPending, Slot: 1,
		Slim: []byte(`{}`), Payload: []byte(`{}`)}
	if err := s.PutObject(s.DB(), o); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.RejectObject(7, o.UID, o.Kind, 1, []byte(`{"message":"refused"}`), ""); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetObject(o.UID)
	if err != nil || got.SyncState != SyncRejected {
		t.Fatalf("object after the refusal: %+v, %v", got, err)
	}
	issues, err := s.UnresolvedIssues(10)
	if err != nil || len(issues) != 1 || issues[0].ObjectUID != o.UID || string(issues[0].Error) != `{"message":"refused"}` {
		t.Fatalf("issues: %+v, %v", issues, err)
	}
}
