package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// NotePayload is an outbox entry of kind store.OutboxNote: Capture's request, to make
// again as its author at the push (sync/notes.go).
type NotePayload struct {
	Collection string    `json:"collection"` // "events" or "enrollments"
	UID        string    `json:"uid"`
	Note       tracker.M `json:"note"` // {"note", "value"}
}

// AddNote adds note to the stored event or enrollment uid that v may write, so it
// shows offline at once, and queues it for central, as one offline tracker write
// (writeTracker). The record's own fields and updatedAt stay as they are: central's
// note request changes nothing else either (checked on 2.42.7.1 and 2.43.2.1, 17
// November 2026), and the overwrite count reads updatedAt as central's. The entry
// waits for any pending save of the record (a record made offline).
// It returns central's *tracker.APIError for a record v cannot write or a note UID the
// record has, and ErrUpgrading while an upgrade copies the store.
func (h *Hub) AddNote(userID int64, v *tracker.Viewer, collection, uid string, note tracker.M) error {
	kind := map[string]string{"events": store.KindEvent, "enrollments": store.KindEnrollment}[collection]
	payload, err := json.Marshal(NotePayload{Collection: collection, UID: uid, Note: note})
	if err != nil {
		return err
	}
	return h.writeTracker(func() error {
		o, aerr := h.Index.NoteTarget(v, kind, uid)
		if aerr != nil {
			return aerr
		}
		full := h.Index.Full(o)
		notes, _ := full["notes"].([]any)
		id := tracker.Str(note, "note")
		if slices.ContainsFunc(notes, func(n any) bool { m, _ := n.(tracker.M); return tracker.Str(m, "note") == id }) {
			return &tracker.APIError{Status: 400, Code: "E1003", Message: "Note `" + id + "` already exists."}
		}
		upd := o.WithData(tracker.Merge(full, tracker.M{"notes": []any{note}}))
		err := h.Store.Tx(context.Background(), func(tx *sql.Tx) error {
			if err := h.Store.PutObject(tx, upd.ToStore()); err != nil {
				return err
			}
			dep := h.Store.LatestPendingSeqFor(tx, []string{uid})
			seq, err := h.Store.AppendOutbox(tx, userID, payload, "", []store.OutboxRef{{UID: uid, Kind: o.Kind}}, dep)
			if err != nil {
				return err
			}
			return h.Store.SetOutboxKind(tx, seq, store.OutboxNote)
		})
		if err != nil {
			return err
		}
		h.Index.Put(upd)
		return nil
	})
}
