package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/dhis2/facility-hub/internal/hubcrypto"
)

// The USB stick's copy of the store (docs/RECOVERY.md, C2; internal/stick): sealed
// outbox entries as they are, so the stick holds nothing the disk does not.

// RawOutbox is an outbox entry as stored, its payload still sealed with the data key
// (bound to its seq), with the objects it names.
type RawOutbox struct {
	Seq          int64       `json:"seq"`
	UserID       int64       `json:"userId"`
	PayloadEnc   []byte      `json:"payloadEnc"`
	CreatedAt    string      `json:"createdAt"`
	State        string      `json:"state"`
	DependsOnSeq int64       `json:"dependsOnSeq,omitempty"`
	Params       string      `json:"params,omitempty"`
	Kind         string      `json:"kind"`
	Objects      []OutboxRef `json:"objects"`
	// Issues are the refusals of its refused objects: without them no list of the
	// restored hub would show what is not sent (review O-04).
	Issues []RawIssue `json:"issues,omitempty"`
}

// RawIssue is an issue as stored, its reason still sealed with the data key (bound to
// its ID, which it keeps: central knows it by that).
type RawIssue struct {
	ID        int64  `json:"id"`
	ObjectUID string `json:"objectUid"`
	Kind      string `json:"kind"`
	UserID    int64  `json:"userId"`
	ErrorEnc  []byte `json:"errorEnc"`
	CreatedAt string `json:"createdAt"`
}

// PendingRaw returns the pending outbox entries as stored, in seq order.
func (s *Store) PendingRaw() ([]*RawOutbox, error) {
	rows, err := s.DB().Query(`SELECT seq, user_id, payload_enc, created_at, state, coalesce(depends_on_seq, 0), params, kind
 FROM outbox WHERE state = ? ORDER BY seq`, OutboxPending)
	var out []*RawOutbox
	err = scanRows(rows, err, func(r *sql.Rows) error {
		e := &RawOutbox{}
		err := r.Scan(&e.Seq, &e.UserID, &e.PayloadEnc, &e.CreatedAt, &e.State, &e.DependsOnSeq, &e.Params, &e.Kind)
		out = append(out, e)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, e := range out {
		if e.Objects, err = s.RefsOf(e.Seq); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(e.Objects, func(o OutboxRef) bool { return o.State == ObjectRefused }) {
			continue
		}
		rows, err := s.DB().Query(`SELECT i.id, i.object_uid, i.kind, i.user_id, i.error_enc, i.created_at FROM issues i
 JOIN outbox_objects oo ON oo.seq = i.outbox_seq AND oo.uid = i.object_uid WHERE i.outbox_seq = ? AND oo.state = ? ORDER BY i.id`, e.Seq, ObjectRefused)
		if err = scanRows(rows, err, func(r *sql.Rows) error {
			var i RawIssue
			err := r.Scan(&i.ID, &i.ObjectUID, &i.Kind, &i.UserID, &i.ErrorEnc, &i.CreatedAt)
			e.Issues = append(e.Issues, i)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// RestoreOutbox puts back entries copied to the stick, as pending. One the store
// already holds (the snapshot had it) takes the stick's version when that is newer: a
// coalesced aggregate edit rewrites its entry in place. objects are the hub's copies the
// entries make, stored in the same transaction (core.RestoreSaves); not when no entry is
// new, since the hub may have changed them after a restore that was cut short at its end.
func (s *Store) RestoreOutbox(entries []*RawOutbox, objects []*Object) (int, error) {
	n := 0
	err := s.Tx(context.Background(), func(tx *sql.Tx) error {
		for _, e := range entries {
			var dep any
			if e.DependsOnSeq > 0 {
				dep = e.DependsOnSeq
			}
			res, err := tx.Exec(`INSERT INTO outbox(seq, user_id, payload_enc, created_at, state, depends_on_seq, params, kind)
 VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(seq) DO UPDATE SET payload_enc = excluded.payload_enc, created_at = excluded.created_at
 WHERE outbox.state = ? AND excluded.created_at > outbox.created_at`,
				e.Seq, e.UserID, e.PayloadEnc, e.CreatedAt, OutboxPending, dep, e.Params, e.Kind, OutboxPending)
			if err != nil {
				return err
			}
			if k, _ := res.RowsAffected(); k == 0 {
				continue
			}
			n++
			for _, o := range e.Objects {
				if _, err := tx.Exec(`INSERT OR IGNORE INTO outbox_objects(seq, uid, kind, created, state) VALUES(?,?,?,?,?)`, e.Seq, o.UID, o.Kind, o.Created, o.State); err != nil {
					return err
				}
			}
			for _, i := range e.Issues { // reported again, under the number central has it by
				if _, err := tx.Exec(`INSERT OR IGNORE INTO issues(id, outbox_seq, object_uid, kind, user_id, error_enc, created_at) VALUES(?,?,?,?,?,?,?)`,
					i.ID, e.Seq, i.ObjectUID, i.Kind, i.UserID, i.ErrorEnc, i.CreatedAt); err != nil {
					return err
				}
			}
		}
		if n == 0 {
			return nil
		}
		for _, o := range objects {
			if err := s.PutObject(tx, o); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

// CopyKeysTo writes a consistent copy of the key file (key slots, identity, settings)
// to dst. Slots bound to the device key are replaced by their copies with the password
// alone, so the copy restores onto new hardware (internal/devkey). A slot the key file no
// longer has stays away: pruning left its copy behind in earlier releases.
func (s *Store) CopyKeysTo(dst string) error {
	os.Remove(dst)
	if _, err := s.Keys.Exec(`VACUUM INTO ?`, dst); err != nil {
		return err
	}
	rows, err := s.DB().Query(`SELECT id, stick_slot FROM users WHERE length(stick_slot) > 0`)
	if err != nil {
		return err
	}
	type slot struct {
		id int64
		b  []byte
	}
	var slots []slot
	err = scanRows(rows, nil, func(r *sql.Rows) error {
		var sl slot
		err := r.Scan(&sl.id, &sl.b)
		slots = append(slots, sl)
		return err
	})
	if err != nil || len(slots) == 0 {
		return err
	}
	db, err := sql.Open("sqlite3", "file:"+(&url.URL{Path: dst}).EscapedPath())
	if err != nil {
		return err
	}
	defer db.Close()
	for _, sl := range slots {
		if _, err := db.Exec(`UPDATE key_slots SET wrapped_dk = ? WHERE id = ? AND length(wrapped_dk) > 0`, sl.b, sl.id); err != nil {
			return err
		}
	}
	return nil
}

// KeysChanged reports the key file's (and its write-ahead log's) last change, to copy
// it only when something changed.
func (s *Store) KeysChanged() int64 {
	var t int64
	for _, p := range []string{s.Path, s.Path + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			t = max(t, fi.ModTime().UnixNano()+fi.Size())
		}
	}
	return t
}

// UnwrapFromKeyFile checks a user's password against a key file that is not open (a
// copy on the USB stick) and returns the data key it unwraps.
func UnwrapFromKeyFile(path, username, password string) (hubcrypto.Key, error) {
	db, err := sql.Open("sqlite3", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var salt, wrapped []byte
	if err := db.QueryRow(`SELECT kek_salt, wrapped_dk FROM key_slots WHERE username = ?`, username).Scan(&salt, &wrapped); err != nil {
		return nil, errors.New("wrong username or password")
	}
	dk, err := hubcrypto.UnwrapDK(wrapped, password, salt)
	if err != nil {
		return nil, errors.New("wrong username or password")
	}
	return dk, nil
}

// MetaFromKeyFile reads a meta value from a key file that is not open, such as a copy
// on the USB stick. Empty if it cannot be read.
func MetaFromKeyFile(path, key string) string {
	db, err := sql.Open("sqlite3", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		return ""
	}
	defer db.Close()
	var v string
	db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	return v
}

// Size is the store's size on disk (key file and data file), for checking a snapshot
// fits.
func (s *Store) Size() int64 {
	var n int64
	for _, p := range []string{s.Path, DataPath(s.Path)} {
		if fi, err := os.Stat(p); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// usersCols are the data file's users columns a restore needs: tokens and passwords
// stay sealed as stored.
var usersCols = "id, username, user_uid, pat_enc, pat_uid, pat_expires, pw_enc, access_json_enc, access_refreshed_at, last_login_at"

type userRow struct {
	ID                             int64
	Username, UserUID              string
	PATEnc                         []byte
	PATUID, PATExpires             string
	PwEnc, AccessEnc               []byte
	AccessRefreshedAt, LastLoginAt string
}

type stateRow struct {
	Key      string
	ValueEnc []byte
}

// ExportState is what a restore needs of the data file besides the pending saves:
// the users (their tokens, still sealed) and the hub's state (settings, catalog, hub
// token), as JSON. The cached data is left out: central has it.
func (s *Store) ExportState() ([]byte, error) {
	var out struct {
		Users []userRow
		State []stateRow
	}
	rows, err := s.DB().Query(`SELECT ` + usersCols + ` FROM users ORDER BY id`)
	err = scanRows(rows, err, func(r *sql.Rows) error {
		var u userRow
		err := r.Scan(&u.ID, &u.Username, &u.UserUID, &u.PATEnc, &u.PATUID, &u.PATExpires, &u.PwEnc, &u.AccessEnc,
			&u.AccessRefreshedAt, &u.LastLoginAt)
		out.Users = append(out.Users, u)
		return err
	})
	if err != nil {
		return nil, err
	}
	rows, err = s.DB().Query(`SELECT key, value_enc FROM state ORDER BY key`)
	err = scanRows(rows, err, func(r *sql.Rows) error {
		var st stateRow
		err := r.Scan(&st.Key, &st.ValueEnc)
		out.State = append(out.State, st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// ImportState puts back what ExportState wrote, into a restored hub's new data file.
func (s *Store) ImportState(b []byte) error {
	var in struct {
		Users []userRow
		State []stateRow
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	return s.Tx(context.Background(), func(tx *sql.Tx) error {
		for _, u := range in.Users {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO users(`+usersCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)`, u.ID, u.Username,
				u.UserUID, u.PATEnc, u.PATUID, u.PATExpires, u.PwEnc, u.AccessEnc, u.AccessRefreshedAt, u.LastLoginAt); err != nil {
				return err
			}
		}
		for _, st := range in.State {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO state(key, value_enc) VALUES(?,?)`, st.Key, st.ValueEnc); err != nil {
				return err
			}
		}
		// The old disk's issues stay on central under this hub's ID and their numbers
		// (docs/RECOVERY.md). The new file would start at 1 again and write over them, so
		// it goes on from the time in seconds: higher than any count, and than the start
		// of an earlier restore (review O-16).
		if _, err := tx.Exec(`DELETE FROM sqlite_sequence WHERE name = 'issues'`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO sqlite_sequence(name, seq) SELECT 'issues', max(?, coalesce((SELECT max(id) FROM issues), 0))`, time.Now().Unix())
		return err
	})
}

// PendingWithoutUser counts pending saves whose user has no row on this hub (a hub
// restored from a copy older than that user): they cannot be pushed as their author.
func (s *Store) PendingWithoutUser() int {
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM outbox o WHERE o.state = ?
 AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id)`, OutboxPending).Scan(&n)
	return n
}
