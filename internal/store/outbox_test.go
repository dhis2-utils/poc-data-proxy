package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/hubcrypto"
)

// Saves central accepted leave the outbox SentOutboxKept after they were sent: the hub
// keeps no copy of patient data past what the country chose, and the outbox does not
// grow for ever. Refused and waiting saves stay until resolved, however old; discarded
// ones stay as long as sent ones, from the discard.
func TestPruneSentOutbox(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	add := func(uid string) int64 {
		t.Helper()
		var seq int64
		err := s.Tx(context.Background(), func(tx *sql.Tx) error {
			var err error
			seq, err = s.AppendOutbox(tx, 1, []byte(`{}`), "", []OutboxRef{{UID: uid, Kind: KindEvent}}, 0)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	long := time.Now().Add(-SentOutboxKept - time.Hour).UTC().Format(time.RFC3339Nano)
	recent := time.Now().Add(-SentOutboxKept + time.Hour).UTC().Format(time.RFC3339Nano)
	age := func(seq int64, col, at string) {
		t.Helper()
		if _, err := s.DB().Exec(`UPDATE outbox SET `+col+`=? WHERE seq=?`, at, seq); err != nil {
			t.Fatal(err)
		}
	}

	oldSent, newSent, lateSent := add("EvOldSent01"), add("EvNewSent01"), add("EvLateSent1")
	refused, partial, pending := add("EvRefused01"), add("EvPartial01"), add("EvPending01")
	oldDiscarded, newDiscarded := add("EvOldDisc01"), add("EvNewDisc01")
	for _, seq := range []int64{oldSent, newSent, lateSent} {
		if err := s.FinishOutbox(seq, OutboxSynced, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.FinishOutbox(refused, OutboxRejected, "refused")
	s.FinishOutbox(partial, OutboxPartial, "partly refused")
	for _, seq := range []int64{oldDiscarded, newDiscarded} {
		s.FinishOutbox(seq, OutboxRejected, "refused")
	}
	// Discarded by a hub manager: kept as long after the discard as a sent entry.
	if n, err := s.DiscardOutbox([]OutboxObject{{oldDiscarded, "EvOldDisc01"}, {newDiscarded, "EvNewDisc01"}}); err != nil || n != 2 {
		t.Fatalf("discarded %d, %v; want 2", n, err)
	}
	age(oldDiscarded, "sent_at", long)
	for _, seq := range []int64{oldSent, newSent, lateSent, refused, partial, pending, oldDiscarded, newDiscarded} {
		age(seq, "created_at", long)
	}
	age(oldSent, "sent_at", long)
	age(newSent, "sent_at", recent)
	// lateSent: made long ago, sent just now (it waited): kept from when it was sent.

	n, err := s.PruneSentOutbox()
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v; want 2", n, err)
	}
	for seq, want := range map[int64]string{oldSent: "", newSent: OutboxSynced, lateSent: OutboxSynced,
		refused: OutboxRejected, partial: OutboxPartial, pending: OutboxPending, oldDiscarded: "", newDiscarded: OutboxDiscarded} {
		if got := s.OutboxState(seq); got != want {
			t.Errorf("entry %d: %q, want %q", seq, got, want)
		}
	}
	var refs int
	s.DB().QueryRow(`SELECT count(*) FROM outbox_objects WHERE seq=?`, oldSent).Scan(&refs)
	if refs != 0 {
		t.Errorf("objects of a pruned entry left: %d", refs)
	}

	// Sent before this release (no time of sending): its creation stands in.
	legacy := add("EvLegacy001")
	s.FinishOutbox(legacy, OutboxSynced, "")
	age(legacy, "created_at", long)
	age(legacy, "sent_at", "")
	if n, err := s.PruneSentOutbox(); err != nil || n != 1 || s.OutboxState(legacy) != "" {
		t.Fatalf("legacy entry: pruned %d, %v, state %q", n, err, s.OutboxState(legacy))
	}
}

// An entry that waits for another pending entry (its parent, whose author must log in
// again, say) is not one the push can send now (review R-21): its author is not
// listed for it.
func TestPendingAuthorsSkipsWaitingChildren(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	add := func(user, dep int64, uid string) int64 {
		t.Helper()
		var seq int64
		err := s.Tx(context.Background(), func(tx *sql.Tx) error {
			var err error
			seq, err = s.AppendOutbox(tx, user, []byte(`{}`), "", []OutboxRef{{UID: uid, Kind: KindEvent}}, dep)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	parent := add(1, 0, "ParentEv001")
	add(2, parent, "ChildEv0001")
	if got := s.PendingAuthors(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("authors %v, want only the parent's", got)
	}
	if err := s.FinishOutbox(parent, OutboxSynced, ""); err != nil {
		t.Fatal(err)
	}
	if got := s.PendingAuthors(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("authors %v after the parent was sent, want the child's", got)
	}
}

// An object created on this hub counts as never on central until central accepts a
// save of it (review R-47); the stick's copy of the outbox keeps the mark.
func TestNeverOnCentral(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	err = s.Tx(context.Background(), func(tx *sql.Tx) error {
		_, err := s.AppendOutbox(tx, 1, []byte(`{}`), "", []OutboxRef{{UID: "EvNew000001", Kind: KindEvent, Created: true},
			{UID: "EvOld000001", Kind: KindEvent}}, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !s.NeverOnCentral("EvNew000001") || s.NeverOnCentral("EvOld000001") {
		t.Fatal("created mark not recorded")
	}
	raw, err := s.PendingRaw()
	if err != nil || len(raw) != 1 {
		t.Fatal(raw, err)
	}
	for _, o := range raw[0].Objects {
		if o.Created != (o.UID == "EvNew000001") {
			t.Errorf("stick copy: %+v", o)
		}
	}
	if err := s.AcceptObject(SavedOnline, "EvNew000001", nil); err != nil {
		t.Fatal(err)
	}
	if s.NeverOnCentral("EvNew000001") {
		t.Error("still never on central after central accepted it")
	}
}

// openStore is an empty store with a data key.
func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	return s
}

// Migration 10 gives the objects of refused saves what became of them: refused while
// their issue is open, done when central took them or they were fixed since. The
// objects of a waiting save wait.
func TestObjectOutcomeMigration(t *testing.T) {
	s := openStore(t)
	db := s.DB()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE outbox_objects DROP COLUMN state`)
	exec(`ALTER TABLE outbox DROP COLUMN unanswered_at`)
	exec(`ALTER TABLE outbox DROP COLUMN unanswered_secs`)
	exec(`PRAGMA user_version = 9`)
	entry := func(seq int64, kind, state string) {
		exec(`INSERT INTO outbox(seq, user_id, payload_enc, created_at, state, kind) VALUES(?,1,x'00','2026-11-01T00:00:00Z',?,?)`, seq, state, kind)
	}
	object := func(seq int64, uid, syncState string, issue bool) {
		exec(`INSERT INTO outbox_objects(seq, uid, kind) VALUES(?,?,'event')`, seq, uid)
		if syncState != "" {
			b := []byte(`{}`)
			if err := s.PutObject(db, &Object{UID: uid, Kind: KindEvent, Origin: OriginLocal, SyncState: syncState, Slot: s.MaxSlot() + 1, Slim: b, Payload: b}); err != nil {
				t.Fatal(err)
			}
		}
		if issue {
			exec(`INSERT INTO issues(outbox_seq, object_uid, kind, user_id, error_enc, created_at) VALUES(?,?,'event',1,x'00','2026-11-01T00:00:00Z')`, seq, uid)
		}
	}
	entry(1, OutboxTracker, OutboxPartial)
	object(1, "EvTaken0001", SyncSynced, false)
	object(1, "EvRefused01", SyncRejected, true)
	object(1, "EvFixed0001", SyncSynced, true)
	object(1, "EvSupers001", SyncSuperseded, true)
	entry(2, OutboxTracker, OutboxPending)
	object(2, "EvWaiting01", SyncPending, false)
	entry(3, OutboxAggregate, OutboxRejected)
	object(3, "cell", "", true)
	// Partly accepted, resent, and waiting for its author's login: the release before
	// skipped what central had taken by the state of the hub's copy.
	entry(4, OutboxTracker, OutboxPending)
	exec(`UPDATE outbox SET attempts = 2 WHERE seq = 4`)
	object(4, "EvTaken0002", SyncSynced, false)
	object(4, "EvResent001", SyncPending, true)
	// Not sent yet: central took the record from another save only.
	entry(5, OutboxTracker, OutboxPending)
	object(5, "EvUnsent001", SyncSynced, false)
	if err := migrate(db, dataMigrations, true); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"EvTaken0001": ObjectDone, "EvRefused01": ObjectRefused, "EvFixed0001": ObjectDone,
		"EvSupers001": ObjectRefused, "EvWaiting01": ObjectWaiting, "cell": ObjectWaiting,
		"EvTaken0002": ObjectDone, "EvResent001": ObjectWaiting, "EvUnsent001": ObjectWaiting}
	for seq := int64(1); seq <= 5; seq++ {
		refs, err := s.RefsOf(seq)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range refs {
			if r.State != want[r.UID] {
				t.Errorf("%s is %q, want %q", r.UID, r.State, want[r.UID])
			}
		}
	}
}

// Of a save cut short by a crash, only what central has not taken yet is left to send,
// and the entry's state follows from what became of each object (review O-05).
func TestEntryStateFollowsItsObjects(t *testing.T) {
	s := openStore(t)
	var seq int64
	if err := s.Tx(context.Background(), func(tx *sql.Tx) (err error) {
		seq, err = s.AppendOutbox(tx, 1, []byte(`{}`), "", []OutboxRef{{UID: "TeTaken0001", Kind: KindTrackedEntity}, {UID: "EvRefused01", Kind: KindEvent}}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	step := func(err error, uid, want string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		refs, err := s.RefsOf(seq)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range refs {
			if r.UID == uid && r.State != want {
				t.Fatalf("%s is %q, want %q", uid, r.State, want)
			}
		}
	}
	finish := func(want string) {
		t.Helper()
		if got, err := s.FinishTracker(seq, ""); err != nil || got != want {
			t.Fatalf("entry %q (%v), want %q", got, err, want)
		}
	}
	step(s.AcceptObject(seq, "TeTaken0001", nil), "TeTaken0001", ObjectDone)
	step(nil, "EvRefused01", ObjectWaiting)
	step(s.RejectObject(seq, "EvRefused01", KindEvent, 1, []byte(`{}`), ""), "EvRefused01", ObjectRefused)
	finish(OutboxPartial)
	if _, err := s.Requeue([]OutboxObject{{seq, "EvRefused01"}}, 0); err != nil {
		t.Fatal(err)
	}
	step(nil, "EvRefused01", ObjectWaiting)
	step(nil, "TeTaken0001", ObjectDone)
	if open, err := s.UnresolvedIssues(10); err != nil || len(open) != 0 {
		t.Fatalf("%d issues open while the save goes again (%v)", len(open), err)
	}
	step(s.AcceptObject(seq, "EvRefused01", nil), "EvRefused01", ObjectDone)
	finish(OutboxSynced)
}

// A count that could not be read is an error, not "nothing unsent": a reset and an
// upgrade go by it (review O-36).
func TestCountOutboxTellsAFailedRead(t *testing.T) {
	s := openStore(t)
	if n, err := s.CountOutboxErr(OutboxPending, OutboxRejected); n != 0 || err != nil {
		t.Fatalf("empty outbox: %d %v", n, err)
	}
	if _, err := s.DB().Exec(`ALTER TABLE outbox RENAME TO outbox_gone`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CountOutboxErr(OutboxPending); err == nil {
		t.Fatal("a failed count gives no error")
	}
}

// What central gives no answer to is counted by the time between attempts, an hour at
// most for each, and only while it answers other requests; an answer starts it again
// (review O-08).
func TestUnansweredTimeLeavesOutagesOut(t *testing.T) {
	s := openStore(t)
	var seq int64
	if err := s.Tx(context.Background(), func(tx *sql.Tx) (err error) {
		seq, err = s.AppendOutbox(tx, 1, []byte(`{}`), "", []OutboxRef{{UID: "TeWaits0001", Kind: KindTrackedEntity}}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	attempt := func(since time.Duration, others bool, want time.Duration) {
		t.Helper()
		if _, err := s.DB().Exec(`UPDATE outbox SET unanswered_at = iif(unanswered_at = '', '', ?)`,
			time.Now().Add(-since).UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.NoteUnanswered(seq, "504", others); err != nil || got != want {
			t.Errorf("%v after the last attempt, others answered %v: %v (%v), want %v", since, others, got, err, want)
		}
	}
	attempt(0, true, 0) // the first
	attempt(15*time.Minute, true, 15*time.Minute)
	attempt(15*time.Minute, false, 15*time.Minute)
	attempt(72*time.Hour, true, 75*time.Minute)
	attempt(-time.Hour, true, 75*time.Minute) // the hub's clock was set back
	if err := s.NoteAttempt(seq, "central returned 500"); err != nil {
		t.Fatal(err)
	}
	attempt(15*time.Minute, true, 0)
}
