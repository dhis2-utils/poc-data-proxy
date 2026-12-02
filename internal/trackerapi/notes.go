package trackerapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// noteRe is Capture web's request adding a note to an existing event or enrollment.
var noteRe = regexp.MustCompile(`^/api/tracker/(events|enrollments)/([A-Za-z0-9]{11})/note$`)

// serveNote takes a note on an existing event or enrollment while the hub answers
// itself (PENDING.md, item 24): the note shows at once on the hub's copy, and the push
// makes Capture's request again as the author (sync/notes.go). The answer is
// central's: the note's UID and value. As on central, a note UID the record already
// has is refused (400, E1003), and a record the user cannot read is not found (404).
func (a *API) serveNote(w http.ResponseWriter, sess *core.Session, v *tracker.Viewer, collection, uid string, body []byte) {
	var in struct {
		Note  string `json:"note"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		a.H.WebError(w, 400, "Invalid JSON payload: "+err.Error(), "")
		return
	}
	if strings.TrimSpace(in.Value) == "" {
		a.H.WebError(w, 400, "Note value is required.", "")
		return
	}
	if in.Note == "" {
		in.Note = tracker.NewUID()
	} else if !tracker.ValidUID(in.Note) {
		a.H.WebError(w, 400, "Invalid note UID: "+in.Note, "")
		return
	}
	u, _ := a.H.Store.UserByID(sess.UserID)
	note := tracker.M{"note": in.Note, "value": in.Value, "storedAt": tracker.DHIS2Time(a.H.CentralNow()),
		"storedBy": u.Username, "createdBy": tracker.M{"uid": u.UserUID, "username": u.Username}}
	if err := a.H.AddNote(sess.UserID, v, collection, uid, note); err != nil {
		var aerr *tracker.APIError
		switch {
		case errors.Is(err, core.ErrUpgrading):
			a.H.UpgradingError(w)
		case errors.As(err, &aerr):
			a.H.WebError(w, aerr.Status, aerr.Message, aerr.Code)
		default:
			a.H.WebError(w, 500, err.Error(), "")
		}
		return
	}
	core.WriteJSON(w, 200, tracker.M{"note": in.Note, "value": in.Value})
}
