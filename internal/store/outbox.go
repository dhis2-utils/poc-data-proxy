package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/hubcrypto"
)

// Outbox entry kinds.
const (
	OutboxTracker   = "tracker"
	OutboxAggregate = "aggregate"
	// OutboxNote is a note added offline to an existing event or enrollment, pushed
	// with the request Capture made (sync/notes.go). Filed under its record in
	// outbox_objects, so Resend and Discard reach it as they reach other saves.
	OutboxNote = "note"
)

// Outbox entry states.
const (
	OutboxPending  = "pending"
	OutboxSynced   = "synced"   // every object accepted by central
	OutboxPartial  = "partial"  // some objects rejected or blocked
	OutboxRejected = "rejected" // every object rejected or blocked
	// OutboxDiscarded: refused, and then discarded by a hub manager (the Facility Hub
	// app's Discard). Kept SentOutboxKept, as a sent entry is, then pruned.
	OutboxDiscarded = "discarded"
)

type OutboxEntry struct {
	Seq          int64
	UserID       int64
	Payload      []byte // flat tracker payload as pushed to central
	CreatedAt    string
	State        string
	Attempts     int
	LastError    string
	DependsOnSeq int64
	UIDs         []string
	// Params are the client's import flags to send along on push, as a query
	// string ("skipSideEffects=true"); empty for none.
	Params string
	Kind   string // OutboxTracker, OutboxAggregate or OutboxNote
	// UnansweredAt is when central last gave the entry no answer about its objects, "" when
	// it was not sent yet or answered since (NoteUnanswered).
	UnansweredAt string
	// Damaged says why the payload cannot be read (hubcrypto.ErrDecrypt), nil when it can.
	Damaged error
}

// What became of an object of a tracker entry. The push sends the waiting ones only,
// whatever other saves of the object did meanwhile (review O-05). Aggregate edits and
// notes leave their rows waiting: their entry's state says it all.
const (
	ObjectWaiting = ""
	ObjectRefused = "refused" // or blocked: its issue is open
	ObjectDone    = "done"    // accepted by central, covered by a later save, or discarded
)

// OutboxRef is an object UID + kind in an outbox entry. Created: the entry creates the
// object on this hub, or stands for one that did (DiscardOutbox); cleared once central
// accepts the object (AcceptObject). State:
// what became of it, so that a save restored from the USB stick sends only what waits.
type OutboxRef struct {
	UID, Kind string
	Created   bool   `json:"created,omitempty"`
	State     string `json:"state,omitempty"`
}

// OutboxObject is one object of one save: what a refusal, a Resend and a Discard are about.
type OutboxObject struct {
	Seq int64
	UID string
}

// AppendOutbox adds an entry and returns its seq. dependsOn is 0 for none.
func (s *Store) AppendOutbox(tx *sql.Tx, userID int64, payload []byte, params string, refs []OutboxRef, dependsOn int64) (int64, error) {
	var dep any
	if dependsOn > 0 {
		dep = dependsOn
	}
	// Seal after insert so the AAD can include the seq.
	res, err := tx.Exec(`INSERT INTO outbox(user_id, payload_enc, created_at, state, depends_on_seq, params) VALUES(?,?,?,?,?,?)`,
		userID, []byte{}, Now(), OutboxPending, dep, params)
	if err != nil {
		return 0, err
	}
	seq, _ := res.LastInsertId()
	if err := s.ReplaceTrackerPayload(tx, seq, payload); err != nil {
		return 0, err
	}
	for _, r := range refs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO outbox_objects(seq, uid, kind, created) VALUES(?,?,?,?)`, seq, r.UID, r.Kind, r.Created); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

// SavedOnline stands for the entry of a save that went to central without the outbox:
// it is later than every entry.
const SavedOnline int64 = math.MaxInt64

// AcceptObject records, in one transaction, that central accepted uid from entry seq (or
// SavedOnline): the entry is done with it, it is no longer an object only this hub has,
// and the refused saves of it that this one covers close (refusal.Accepted).
func (s *Store) AcceptObject(seq int64, uid string, covered []int64) error {
	return s.Tx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE outbox_objects SET created = 0 WHERE uid = ? AND created = 1`, uid); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE outbox_objects SET state = ? WHERE seq = ? AND uid = ?`, ObjectDone, seq, uid); err != nil {
			return err
		}
		for _, c := range covered {
			if _, _, err := closeRefused(tx, OutboxObject{c, uid}, OutboxSynced); err != nil {
				return err
			}
		}
		return s.settleObject(tx, uid)
	})
}

// closeRefused marks a refused object of an entry done, and the entry as state once
// nothing in it is refused any more. An aggregate edit or a note has no refused object:
// its entry closes. It reports whether it closed the object's refusal, and the entry.
func closeRefused(tx *sql.Tx, o OutboxObject, state string) (object, entry bool, err error) {
	res, err := tx.Exec(`UPDATE outbox_objects SET state = ? WHERE seq = ? AND uid = ? AND state = ?`, ObjectDone, o.Seq, o.UID, ObjectRefused)
	if err != nil {
		return false, false, err
	}
	objs, _ := res.RowsAffected()
	res, err = tx.Exec(`UPDATE outbox SET state = ?, sent_at = ? WHERE seq = ? AND state IN (?,?)
 AND NOT EXISTS (SELECT 1 FROM outbox_objects oo WHERE oo.seq = outbox.seq AND oo.state = ?)`,
		state, Now(), o.Seq, OutboxRejected, OutboxPartial, ObjectRefused)
	if err != nil {
		return false, false, err
	}
	n, _ := res.RowsAffected()
	return objs > 0, n > 0, nil
}

// settleObject sets the state of the hub's copy after a save of uid was accepted or
// discarded: pending while another save of it waits; superseded while one is still
// refused, as central's version has moved on without it, or rejected when central never
// had the object; else synced. A refusal that becomes superseded is reported to central
// again, to say so.
func (s *Store) settleObject(tx *sql.Tx, uid string) error {
	waiting, err := saveWaits(tx, uid)
	if err != nil {
		return err
	}
	var refused, created bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM outbox_objects WHERE uid = ?1 AND state = ?2),
 EXISTS (SELECT 1 FROM outbox_objects WHERE uid = ?1 AND created = 1)`, uid, ObjectRefused).Scan(&refused, &created); err != nil {
		return err
	}
	state := SyncSynced
	switch {
	case waiting:
		state = SyncPending
	case refused && created:
		state = SyncRejected
	case refused:
		state = SyncSuperseded
		var was string
		if err := tx.QueryRow(`SELECT sync_state FROM objects WHERE uid = ?`, uid).Scan(&was); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if was != state {
			if err := s.ReportIssuesAgain(tx, uid); err != nil {
				return err
			}
		}
	}
	return s.SetSyncState(tx, uid, state)
}

// SaveWaits reports whether a save of the object uid waits to be pushed (a note added to
// it does not change it, and does not count).
func (s *Store) SaveWaits(uid string) (bool, error) { return saveWaits(s.DB(), uid) }

func saveWaits(q rowQuerier, uid string) (waits bool, err error) {
	err = q.QueryRow(`SELECT EXISTS (SELECT 1 FROM outbox_objects oo JOIN outbox o ON o.seq = oo.seq
 WHERE oo.uid = ? AND oo.state = ? AND o.state = ? AND o.kind = ?)`, uid, ObjectWaiting, OutboxPending, OutboxTracker).Scan(&waits)
	return waits, err
}

// SavesOf reports whether the outbox knows a save of uid that acceptance changes
// anything about, and the entries in which it is refused, oldest first.
func (s *Store) SavesOf(uid string) (any bool, refused []int64, err error) {
	rows, err := s.DB().Query(`SELECT seq, state, created FROM outbox_objects WHERE uid = ? ORDER BY seq`, uid)
	err = scanRows(rows, err, func(r *sql.Rows) error {
		var seq int64
		var state string
		var created bool
		err := r.Scan(&seq, &state, &created)
		if state == ObjectRefused {
			refused = append(refused, seq)
		}
		any = any || created || state == ObjectRefused
		return err
	})
	return any, refused, err
}

// RefsOf are the objects of the entry seq.
func (s *Store) RefsOf(seq int64) ([]OutboxRef, error) {
	var out []OutboxRef
	rows, err := s.DB().Query(`SELECT uid, kind, created, state FROM outbox_objects WHERE seq = ?`, seq)
	err = scanRows(rows, err, func(r *sql.Rows) error {
		var o OutboxRef
		err := r.Scan(&o.UID, &o.Kind, &o.Created, &o.State)
		out = append(out, o)
		return err
	})
	return out, err
}

// NeverOnCentral reports whether uid was created on this hub and central has accepted
// no save of it since. Unknown for a save made before the hub recorded this (false).
func (s *Store) NeverOnCentral(uid string) bool {
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM outbox_objects WHERE uid = ? AND created = 1`, uid).Scan(&n)
	return n > 0
}

// PendingAuthors returns the users with pending entries the push would try now,
// without opening any entry: not those that wait for a pending entry they depend on
// (review R-21), as the push skips them.
func (s *Store) PendingAuthors() []int64 {
	rows, err := s.DB().Query(`SELECT DISTINCT user_id FROM outbox o WHERE state = ?1 AND NOT EXISTS
 (SELECT 1 FROM outbox p WHERE p.seq = o.depends_on_seq AND p.state = ?1)`, OutboxPending)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// LatestPendingSeqFor returns the highest seq of a pending entry in which any of uids waits.
func (s *Store) LatestPendingSeqFor(q rowQuerier, uids []string) int64 {
	return latestPendingBefore(q, math.MaxInt64, uids)
}

// EarlierPendingSeqFor is LatestPendingSeqFor among the entries before seq.
func (s *Store) EarlierPendingSeqFor(seq int64, uids []string) int64 {
	return latestPendingBefore(s.DB(), seq, uids)
}

// EarlierPendingSeqsFor are all such entries in which uid waits.
func (s *Store) EarlierPendingSeqsFor(seq int64, uid string) ([]int64, error) {
	var seqs []int64
	rows, err := s.DB().Query(`SELECT o.seq FROM outbox o JOIN outbox_objects oo ON oo.seq=o.seq
 WHERE o.state=? AND o.seq<? AND oo.state=? AND oo.uid=?`, OutboxPending, seq, ObjectWaiting, uid)
	err = scanRows(rows, err, func(r *sql.Rows) error {
		var n int64
		err := r.Scan(&n)
		seqs = append(seqs, n)
		return err
	})
	return seqs, err
}

// ReplaceTrackerPayload replaces what the tracker entry seq holds.
func (s *Store) ReplaceTrackerPayload(tx *sql.Tx, seq int64, payload []byte) error {
	ct, err := s.Seal(fmt.Sprintf("outbox:%d", seq), payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE outbox SET payload_enc=? WHERE seq=?`, ct, seq)
	return err
}

type rowQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

func latestPendingBefore(q rowQuerier, before int64, uids []string) int64 {
	if len(uids) == 0 {
		return 0
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(uids)), ",")
	args := []any{OutboxPending, before, ObjectWaiting}
	for _, u := range uids {
		args = append(args, u)
	}
	var seq sql.NullInt64
	q.QueryRow(`SELECT max(o.seq) FROM outbox o JOIN outbox_objects oo ON oo.seq=o.seq
 WHERE o.state=? AND o.seq<? AND oo.state=? AND oo.uid IN (`+ph+`)`, args...).Scan(&seq)
	return seq.Int64
}

// DependOn has the entry seq wait for the earlier entry on (PendingAuthors, and the push).
func (s *Store) DependOn(seq, on int64) error {
	_, err := s.write(`UPDATE outbox SET depends_on_seq=? WHERE seq=?`, on, seq)
	return err
}

// HasPendingOutboxFor reports whether uid is in a pending entry other than exceptSeq.
func (s *Store) HasPendingOutboxFor(uid string, exceptSeq int64) bool {
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM outbox o JOIN outbox_objects oo ON oo.seq=o.seq
 WHERE o.state=? AND oo.uid=? AND o.seq<>?`, OutboxPending, uid, exceptSeq).Scan(&n)
	return n > 0
}

func (s *Store) scanOutbox(rows *sql.Rows, withPayload bool) ([]*OutboxEntry, error) {
	defer rows.Close()
	var out []*OutboxEntry
	for rows.Next() {
		e := &OutboxEntry{}
		var ct, errCT []byte
		var dep sql.NullInt64
		if err := rows.Scan(&e.Seq, &e.UserID, &ct, &e.CreatedAt, &e.State, &e.Attempts, &errCT, &dep, &e.Params, &e.Kind, &e.UnansweredAt); err != nil {
			return nil, err
		}
		e.DependsOnSeq = dep.Int64
		if withPayload {
			var err error
			if e.Payload, err = s.OpenBlob(fmt.Sprintf("outbox:%d", e.Seq), ct); errors.Is(err, hubcrypto.ErrDecrypt) {
				e.Damaged = err // this one only: the other saves go on (review O-15)
			} else if err != nil {
				return nil, err
			}
		}
		if len(errCT) > 0 {
			if b, err := s.OpenBlob(fmt.Sprintf("outbox-err:%d", e.Seq), errCT); err == nil {
				e.LastError = string(b)
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

const outboxCols = `seq, user_id, payload_enc, created_at, state, attempts, last_error_enc, depends_on_seq, params, kind, unanswered_at`

// PendingOutbox returns pending entries in seq order, with payloads.
func (s *Store) PendingOutbox() ([]*OutboxEntry, error) {
	rows, err := s.DB().Query(`SELECT `+outboxCols+` FROM outbox WHERE state=? ORDER BY seq`, OutboxPending)
	if err != nil {
		return nil, err
	}
	return s.scanOutbox(rows, true)
}

// RecentOutbox returns the last n entries without payloads (admin UI).
func (s *Store) RecentOutbox(n int) ([]*OutboxEntry, error) {
	rows, err := s.DB().Query(`SELECT `+outboxCols+` FROM outbox ORDER BY seq DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	es, err := s.scanOutbox(rows, false)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		r, err := s.DB().Query(`SELECT uid FROM outbox_objects WHERE seq=? ORDER BY uid`, e.Seq)
		if err != nil {
			return nil, err
		}
		for r.Next() {
			var u string
			r.Scan(&u)
			e.UIDs = append(e.UIDs, u)
		}
		r.Close()
	}
	return es, nil
}

func (s *Store) OutboxState(seq int64) string {
	var st string
	s.DB().QueryRow(`SELECT state FROM outbox WHERE seq=?`, seq).Scan(&st)
	return st
}

func (s *Store) FinishOutbox(seq int64, state, lastError string) error {
	return s.Tx(context.Background(), func(tx *sql.Tx) error { return s.finishOutbox(tx, seq, state, lastError) })
}

func (s *Store) finishOutbox(tx *sql.Tx, seq int64, state, lastError string) error {
	var ct []byte
	if lastError != "" {
		var err error
		if ct, err = s.Seal(fmt.Sprintf("outbox-err:%d", seq), []byte(lastError)); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE outbox SET state=?, attempts=attempts+1, unanswered_at='', unanswered_secs=0, last_error_enc=?,
 sent_at=iif(?=?, ?, sent_at) WHERE seq=?`, state, ct, state, OutboxSynced, Now(), seq)
	return err
}

// FinishTracker finishes a tracker entry with the state its objects give it: rejected
// or partial while any is refused, else synced. One of its objects may have been
// settled by an earlier push of the entry, or by a later save. The entry stays pending
// while an object waits: an online fix can release a refused one (Requeue) while the
// push waits for central's answer about the others.
func (s *Store) FinishTracker(seq int64, lastError string) (state string, err error) {
	err = s.Tx(context.Background(), func(tx *sql.Tx) error {
		var waiting, refused, done int
		if err := tx.QueryRow(`SELECT count(*) FILTER (WHERE state=?2), count(*) FILTER (WHERE state=?3), count(*) FILTER (WHERE state=?4)
 FROM outbox_objects WHERE seq=?1`, seq, ObjectWaiting, ObjectRefused, ObjectDone).Scan(&waiting, &refused, &done); err != nil {
			return err
		}
		switch {
		case waiting > 0:
			state = OutboxPending
		case refused > 0 && done > 0:
			state = OutboxPartial
		case refused > 0:
			state = OutboxRejected
		default:
			state = OutboxSynced
		}
		return s.finishOutbox(tx, seq, state, lastError)
	})
	return state, err
}

// NoteAttempt records an attempt that will be retried, other than one central gave no
// answer to (NoteUnanswered).
func (s *Store) NoteAttempt(seq int64, lastError string) error {
	ct, err := s.Seal(fmt.Sprintf("outbox-err:%d", seq), []byte(lastError))
	if err != nil {
		return err
	}
	_, err = s.write(`UPDATE outbox SET attempts=attempts+1, unanswered_at='', unanswered_secs=0, last_error_enc=? WHERE seq=?`, ct, seq)
	return err
}

// maxUnansweredGap is the most that the time between two attempts adds to how long a save
// has gone without central's decision: the hub was off or offline for the rest, or tried
// other saves. An attempt comes every sync interval, 15 minutes by default.
const maxUnansweredGap = time.Hour

// NoteUnanswered records an attempt of an entry that brought no decision from
// central: no answer, a plain 500 or one that is no import report. It returns how long
// this has gone on while central answered other requests: the time since the attempt
// before, up to maxUnansweredGap, is added when others is true, so that an outage adds
// nothing. An answer starts it again (NoteAttempt, FinishOutbox).
func (s *Store) NoteUnanswered(seq int64, lastError string, others bool) (time.Duration, error) {
	ct, err := s.Seal(fmt.Sprintf("outbox-err:%d", seq), []byte(lastError))
	if err != nil {
		return 0, err
	}
	var secs int64
	err = s.Tx(context.Background(), func(tx *sql.Tx) error {
		var at string
		if err := tx.QueryRow(`SELECT unanswered_at, unanswered_secs FROM outbox WHERE seq=?`, seq).Scan(&at, &secs); err != nil {
			return err
		}
		if others && at != "" {
			secs += int64(min(max(time.Since(ParseTime(at)), 0), maxUnansweredGap).Round(time.Second).Seconds())
		}
		_, err := tx.Exec(`UPDATE outbox SET attempts=attempts+1, unanswered_at=?, unanswered_secs=?, last_error_enc=? WHERE seq=?`,
			Now(), secs, ct, seq)
		return err
	})
	return time.Duration(secs) * time.Second, err
}

// CountAggregatePending: aggregate edits and completions waiting to be pushed.
func (s *Store) CountAggregatePending() int {
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM outbox WHERE state=? AND kind=?`, OutboxPending, OutboxAggregate).Scan(&n)
	return n
}

// PendingOutboxByUser counts pending entries per author, without reading them
// (/hub/status asks on every probe, review R-19).
func (s *Store) PendingOutboxByUser() (map[int64]int, error) {
	rows, err := s.DB().Query(`SELECT user_id, count(*) FROM outbox WHERE state=? GROUP BY user_id`, OutboxPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var u int64
		var n int
		if err := rows.Scan(&u, &n); err != nil {
			return nil, err
		}
		out[u] = n
	}
	return out, rows.Err()
}

// CountPendingUntracked counts pending entries that mark no object pending: aggregate
// values and completions, and notes (a tracker save marks its objects).
func (s *Store) CountPendingUntracked() int {
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM outbox WHERE state=? AND kind<>?`, OutboxPending, OutboxTracker).Scan(&n)
	return n
}

func (s *Store) CountOutbox(state string) int {
	n, _ := s.CountOutboxErr(state)
	return n
}

// CountOutboxErr is CountOutbox that tells no entries from a failed read, for deciding
// what may be thrown away: a reset, an upgrade.
func (s *Store) CountOutboxErr(states ...string) (int, error) {
	total := 0
	for _, state := range states {
		var n int
		if err := s.DB().QueryRow(`SELECT count(*) FROM outbox WHERE state=?`, state).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// SetOutboxKind sets the kind of the entry seq, appended by AppendOutbox as tracker.
func (s *Store) SetOutboxKind(tx *sql.Tx, seq int64, kind string) error {
	_, err := tx.Exec(`UPDATE outbox SET kind=? WHERE seq=?`, kind, seq)
	return err
}

// OldestPendingOutbox is when the oldest save still waiting to be pushed was made,
// "" when none waits.
func (s *Store) OldestPendingOutbox() string {
	var t sql.NullString
	s.DB().QueryRow(`SELECT min(created_at) FROM outbox WHERE state=?`, OutboxPending).Scan(&t)
	return t.String
}

// Requeue sends these refused objects again, from the entries that hold them (a retry
// from the Facility Hub app), and nothing else of those entries. An aggregate edit's or
// a note's entry goes again as a whole. A userID other than 0 makes the entries that
// user's, to be sent with their token. It returns the entries requeued.
func (s *Store) Requeue(saves []OutboxObject, userID int64) (int, error) {
	var as any // NULL keeps the author
	if userID != 0 {
		as = userID
	}
	var n int
	err := s.Tx(context.Background(), func(tx *sql.Tx) error {
		n = 0
		for _, o := range saves {
			res, err := tx.Exec(`UPDATE outbox_objects SET state=? WHERE seq=? AND uid=? AND state=?`, ObjectWaiting, o.Seq, o.UID, ObjectRefused)
			if err != nil {
				return err
			}
			if k, _ := res.RowsAffected(); k > 0 {
				if err := s.SetSyncState(tx, o.UID, SyncPending); err != nil {
					return err
				}
			}
			if res, err = tx.Exec(`UPDATE outbox SET state=?, unanswered_at='', unanswered_secs=0, user_id=coalesce(?, user_id) WHERE state IN (?,?) AND seq=?`,
				OutboxPending, as, OutboxRejected, OutboxPartial, o.Seq); err != nil {
				return err
			}
			k, _ := res.RowsAffected()
			n += int(k)
		}
		return nil
	})
	return n, err
}

// DiscardOutbox closes these refused objects, and marks their entries as discarded once
// nothing in them is refused any more; an aggregate edit's or a note's entry at once. It
// returns the entries marked. sent_at is when they were discarded.
func (s *Store) DiscardOutbox(saves []OutboxObject) (int, error) {
	var n int
	err := s.Tx(context.Background(), func(tx *sql.Tx) error {
		n = 0
		for _, o := range saves {
			object, entry, err := closeRefused(tx, o, OutboxDiscarded)
			if err != nil {
				return err
			}
			if entry {
				n++
			}
			if object {
				// The oldest save of it still open stands for the one that created it, which
				// is pruned in time (NeverOnCentral).
				if _, err := tx.Exec(`UPDATE outbox_objects SET created = 1 WHERE uid = ?1
 AND EXISTS (SELECT 1 FROM outbox_objects WHERE uid = ?1 AND created = 1)
 AND seq = (SELECT min(oo.seq) FROM outbox_objects oo JOIN outbox o ON o.seq = oo.seq WHERE oo.uid = ?1 AND o.kind = ?2 AND oo.state <> ?3)`,
					o.UID, OutboxTracker, ObjectDone); err != nil {
					return err
				}
				if err := s.settleObject(tx, o.UID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return n, err
}

// SentOutboxKept is how long an entry central accepted stays in the outbox after it
// was sent: long enough to send it again (a resend from the Facility Hub app), not
// for ever, since each entry is a copy of a save with patient data. A discarded entry
// is kept as long after it was discarded.
const SentOutboxKept = 30 * 24 * time.Hour

// PruneSentOutbox deletes the entries central accepted, or a hub manager discarded,
// more than SentOutboxKept ago, with their object lists. Refused, partly refused and
// pending entries stay until they are resolved. An entry sent before sent_at existed
// counts from its creation.
// Issues may still name a deleted entry's seq: they are open by their object's state
// (tracker) or their entry's refused state (aggregate), and neither is a sent entry.
//
// It deletes pruneBatch entries per transaction, so a save waits for one batch at
// most. The first run after an upgrade has years of entries: 295 000 sent entries of
// 1.5 KB took 24 s in one transaction, with every save queued behind it, and 4.9 s in
// batches (16 ms each); a run with nothing to delete took 6 ms (x86 sandbox,
// 2026-10-28).
func (s *Store) PruneSentOutbox() (int64, error) {
	cutoff := time.Now().Add(-SentOutboxKept).UTC().Format(time.RFC3339Nano)
	const sent = `SELECT seq FROM outbox WHERE state IN (?, ?) AND (CASE sent_at WHEN '' THEN created_at ELSE sent_at END) < ?
 ORDER BY seq LIMIT ?`
	var total int64
	for {
		var n int64
		err := s.Tx(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec(`DELETE FROM outbox_objects WHERE seq IN (`+sent+`)`, OutboxSynced, OutboxDiscarded, cutoff, pruneBatch); err != nil {
				return err
			}
			res, err := tx.Exec(`DELETE FROM outbox WHERE seq IN (`+sent+`)`, OutboxSynced, OutboxDiscarded, cutoff, pruneBatch)
			if err != nil {
				return err
			}
			n, _ = res.RowsAffected()
			return nil
		})
		total += n
		if err != nil || n < pruneBatch {
			return total, err
		}
	}
}

const pruneBatch = 1000
