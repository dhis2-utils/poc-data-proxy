package sync

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/aggregate"
	"github.com/dhis2/facility-hub/internal/central"
	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/refusal"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// --- push (spec 11.1) -------------------------------------------------------------

type pushResult struct {
	userBlocked bool
	stop        bool
	// answered: central took or refused the save. unanswered: it gave the save no
	// answer, and answers other requests (noAnswer).
	answered, unanswered bool
}

// Push sends pending outbox entries in seq order. It sends nothing while local writes
// are frozen for an upgrade: what it marked as sent would be marked in a store that a
// rollback, or the swap, throws away, and be pushed again. After the entries it closes
// the refusals of changes to what central has deleted (closeMoot).
func (w *Worker) Push(ctx context.Context) error {
	w.pushMu.Lock()
	defer w.pushMu.Unlock()
	h := w.H
	w.pushAnswered, w.answersOthers = false, false
	if h.Upgrading.Load() {
		return nil
	}
	if h.API() == nil {
		// Central's import reports are read through the version's handling: the
		// outbox waits for a release that supports central.
		return fmt.Errorf("hub needs upgrade: central runs %s", h.ServerVersion())
	}
	entries, err := h.Store.PendingOutbox()
	if err != nil {
		return err
	}
	// The saves central did not answer last time, or only with an error, go last, the one tried longest ago first,
	// so that each gets its turn: one can take the client's whole time-out, and nothing
	// else has to wait for that (review O-08). What depends on one still waits for it.
	slices.SortStableFunc(entries, func(a, b *store.OutboxEntry) int {
		if a.UnansweredAt == "" || b.UnansweredAt == "" {
			return cmp.Compare(a.UnansweredAt, b.UnansweredAt)
		}
		return store.ParseTime(a.UnansweredAt).Compare(store.ParseTime(b.UnansweredAt))
	})
	skipUser := map[int64]bool{}
	inARow := 0
	for _, e := range entries {
		if e.DependsOnSeq > 0 && h.Store.OutboxState(e.DependsOnSeq) == store.OutboxPending {
			continue // its parent entry has not been pushed yet
		}
		if skipUser[e.UserID] {
			continue
		}
		var res pushResult
		if e.Damaged != nil {
			err = w.refuseDamaged(e, e.Damaged)
		} else if e.Kind == store.OutboxAggregate {
			res, err = w.pushAggregate(ctx, e)
		} else if e.Kind == store.OutboxNote {
			res, err = w.pushNote(ctx, e)
		} else {
			res, err = w.pushEntry(ctx, e)
		}
		if err != nil {
			return err
		}
		if res.userBlocked {
			skipUser[e.UserID] = true
		}
		if res.stop {
			break
		}
		if res.answered {
			inARow = 0
		}
		if res.unanswered {
			if inARow++; inARow == maxUnanswered {
				break
			}
		}
	}
	if err := w.closeMoot(ctx); err != nil {
		return fmt.Errorf("closing refusals of what central deleted: %w", err)
	}
	// The last push is when central last answered one: not when the outbox was found
	// empty, or held only entries refused or kept without asking central (PENDING.md,
	// item 35). How long saves have waited is the heartbeat's oldestPending.
	if w.pushAnswered {
		now := store.Now()
		h.Stats.Set(func(s *core.SyncStats) { s.LastPush = now })
		h.Store.SetPrivate("last_push", now)
	}
	return nil
}

// reject records a refused or blocked object (refusal.Refuse); at is when central
// refused it (its answer's Date; "" for an object blocked before sending).
// An error keeps the entry pending: finished without the refusal, the save would be lost.
func (w *Worker) reject(e *store.OutboxEntry, it *tracker.Item, why refusal.Reason, at string) error {
	if err := w.H.Refusals.Refuse(e.Seq, it, e.UserID, why, at); err != nil {
		return fmt.Errorf("recording a refusal: %w", err)
	}
	slog.Warn("object rejected", "uid", it.UID, "kind", it.Kind, "seq", e.Seq, "reason", tracker.OutgoingMessage(why.Text(), why.Reports))
	return nil
}

// rejectOwn records that the hub refuses the object itself, with its own code.
func (w *Worker) rejectOwn(e *store.OutboxEntry, it *tracker.Item, code, msg string) error {
	return w.reject(e, it, refusal.Reason{Message: msg, Reports: []tracker.ErrorReport{{ErrorCode: code,
		Message: msg, TrackerType: tracker.TrackerType(it.Kind), UID: it.UID}}}, "")
}

// errUnreadable: the entry opens, but holds no save. It names no value of it, for the log.
var errUnreadable = errors.New("the entry opens, but its payload cannot be read")

// refuseDamaged refuses an entry whose payload the disk damaged, or cannot be read
// (errUnreadable): the other saves go on, a hub manager sees which records it held, and
// the hub says its store is damaged when why says so (review O-15).
func (w *Worker) refuseDamaged(e *store.OutboxEntry, why error) error {
	h := w.H
	h.NoteStoreErr(why)
	slog.Error("a save in the outbox is damaged", "seq", e.Seq, "err", why)
	refs, err := h.Store.RefsOf(e.Seq)
	if err != nil {
		return err
	}
	if e.Kind != store.OutboxTracker {
		key := "" // a note's record, or an edit's cell: the longest of the keys it is filed under
		for _, r := range refs {
			if len(r.UID) > len(key) {
				key = r.UID
			}
		}
		if err := h.Refusals.RefuseEdit(e.Seq, key, e.Kind, e.UserID, refusal.Refused(tracker.DamagedCode, tracker.DamagedMessage)); err != nil {
			return err
		}
		return h.Store.FinishOutbox(e.Seq, store.OutboxRejected, tracker.DamagedMessage)
	}
	for _, r := range refs {
		if r.State == store.ObjectWaiting {
			if err := w.rejectOwn(e, &tracker.Item{Kind: r.Kind, UID: r.UID}, tracker.DamagedCode, tracker.DamagedMessage); err != nil {
				return err
			}
		}
	}
	_, err = h.Store.FinishTracker(e.Seq, tracker.DamagedMessage)
	return err
}

// maxUnanswered is how many saves in a row may go without an answer before a push stops:
// each can take the client's whole time-out.
const maxUnanswered = 3

// noAnswer handles a save of any kind that got no answer, or only one that the way to
// central gives (a gateway's time-out). When central does not answer another request
// either, the push stops, err or not, and nothing counts against the save. When it does,
// the push goes on with the others, and the save is refused (refuse) after a day of this, as
// one central fails on (failingRefusedAfter), so that a hub manager sees it.
func (w *Worker) noAnswer(ctx context.Context, e *store.OutboxEntry, why string, err error, refuse func() error) (pushResult, error) {
	h := w.H
	others := w.centralAnswers(ctx)
	unanswered, serr := h.Store.NoteUnanswered(e.Seq, why, others)
	if serr != nil {
		return pushResult{}, serr
	}
	if !others {
		return pushResult{stop: true}, err
	}
	slog.Warn("push: central gave a save no answer, and answers others", "seq", e.Seq, "for", unanswered, "why", why)
	if unanswered >= failingRefusedAfter {
		return pushResult{unanswered: true}, refuse()
	}
	return pushResult{unanswered: true}, nil
}

// failsOn notes that central fails on a save (a plain 500, or a page that is no answer of
// DHIS2's), and reports whether it answers other requests, and whether the save is to be
// refused: after a day of this. Whether central answers others is asked once per push,
// not for each of the hundreds of saves it may fail on, but always anew before a save is
// refused: an outage can have begun since. At worst it counts an hour of that outage.
func (w *Worker) failsOn(ctx context.Context, e *store.OutboxEntry, why string) (others, refuse bool, err error) {
	asked := !w.answersOthers
	if asked {
		w.answersOthers = w.centralAnswers(ctx)
	}
	failing, err := w.H.Store.NoteUnanswered(e.Seq, why, w.answersOthers)
	if err != nil {
		return false, false, err
	}
	refuse = w.answersOthers && failing >= failingRefusedAfter
	if refuse && !asked {
		w.answersOthers = w.centralAnswers(ctx)
		refuse = w.answersOthers
	}
	return w.answersOthers, refuse, nil
}

// centralAnswers reports whether central answers a request that needs its database, as
// a save does: the ping is answered by a web server whose database is down too (review
// O-08). The ping goes first, since it fails fast. A 401 is an answer: central looked
// the hub's token up.
func (w *Worker) centralAnswers(ctx context.Context) bool {
	h := w.H
	if ctx.Err() != nil || h.Monitor.ForcedOffline() || !h.Monitor.Probe(ctx, h.Central.BaseURL()) {
		return false
	}
	var info map[string]json.RawMessage
	err := h.Central.JSON(ctx, "GET", "/api/system/info", nil, h.HubAuth(), &info)
	return err == nil || central.Status(err) == http.StatusUnauthorized
}

// refuseUnanswered refuses what waits in a tracker save central gives no answer.
func (w *Worker) refuseUnanswered(e *store.OutboxEntry) error {
	h := w.H
	var payload tracker.M
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return err
	}
	refs, err := h.Store.RefsOf(e.Seq)
	if err != nil {
		return err
	}
	for _, it := range tracker.Flatten(payload) {
		if slices.ContainsFunc(refs, func(r store.OutboxRef) bool { return r.UID == it.UID && r.State == store.ObjectWaiting }) {
			if err := w.rejectOwn(e, it, tracker.NoAnswerCode, tracker.NoAnswerMessage); err != nil {
				return err
			}
		}
	}
	_, err = h.Store.FinishTracker(e.Seq, tracker.NoAnswerMessage)
	return err
}

func (w *Worker) pushEntry(ctx context.Context, e *store.OutboxEntry) (pushResult, error) {
	h := w.H
	var payload tracker.M
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return pushResult{}, w.refuseDamaged(e, errUnreadable)
	}
	refs, err := h.Store.RefsOf(e.Seq)
	if err != nil {
		return pushResult{}, err
	}
	state := map[string]string{}
	for _, r := range refs {
		state[r.UID] = r.State
	}
	// An entry sent before (a crash, a Resend of one of its objects) has objects central
	// took already, or that stay refused: what each became is kept with the entry, since
	// other saves change the hub's copy too (review O-05).
	items := slices.DeleteFunc(tracker.Flatten(payload), func(it *tracker.Item) bool { return state[it.UID] != store.ObjectWaiting })
	// Every earlier save that still waits and that these objects go after goes first:
	// DependsOnSeq names only the latest one when this was made (review O-11). It is
	// kept, so that the hub knows this save waits too (PendingAuthors).
	if on := h.GoesAfter(items, e.Seq); on > 0 {
		return pushResult{}, h.Store.DependOn(e.Seq, on)
	}
	// Objects whose parent was rejected are blocked, not sent (spec 11.1 step 4).
	blocked, sending := map[string]bool{}, map[string]bool{}
	var send []*tracker.Item
	for _, it := range items {
		if by := h.Refusals.BlockerOf(it, blocked, sending); by != "" {
			blocked[it.UID] = true
			if err := w.reject(e, it, refusal.Blocked(by), ""); err != nil {
				return pushResult{}, err
			}
			continue
		}
		sending[it.UID] = true
		send = append(send, it)
	}
	finish := func(note string) error {
		state, err := h.Store.FinishTracker(e.Seq, note)
		slog.Info("pushed outbox entry", "seq", e.Seq, "sent", len(send), "blocked", len(blocked), "state", state)
		return err
	}
	if len(send) == 0 {
		note := ""
		if len(blocked) > 0 {
			note = "all objects blocked"
		}
		return pushResult{}, finish(note)
	}
	if w.authorGone(e.UserID) {
		// What the refused objects of this entry hold is blocked by them, as when
		// central refuses: a resend of the refused ones sends it along.
		for _, it := range send {
			ps := refusal.Parents(it)
			var err error
			if p := slices.IndexFunc(ps, func(p string) bool { return blocked[p] }); p >= 0 {
				err = w.reject(e, it, refusal.Blocked(ps[p]), "")
			} else {
				err = w.rejectOwn(e, it, tracker.NoLoginCode, tracker.NoLoginMessage)
			}
			if err != nil {
				return pushResult{}, err
			}
			blocked[it.UID] = true
		}
		return pushResult{}, finish(tracker.NoLoginMessage)
	}
	body, _ := json.Marshal(tracker.Flat(send))
	auth, err := h.UpstreamAuth(e.UserID)
	if err != nil {
		h.Store.SetNeedsLogin(e.UserID, true)
		h.Store.NoteAttempt(e.Seq, err.Error())
		return pushResult{userBlocked: true}, nil
	}
	w.countOverwrites(ctx, e, auth) // telemetry (sync/overwrites.go)
	path := "/api/tracker?async=false&atomicMode=OBJECT&importStrategy=CREATE_AND_UPDATE"
	if e.Params != "" {
		path += "&" + e.Params
	}
	resp, err := h.Central.Do(ctx, "POST", path, body, auth, nil)
	refuse := func() error { return w.refuseUnanswered(e) }
	if err != nil {
		return w.noAnswer(ctx, e, err.Error(), err, refuse)
	}
	w.pushAnswered = true
	rb, rerr := io.ReadAll(resp.Body)
	resp.Body.Close()
	refusedAt := "" // central's clock, for telling a later change on central apart
	if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		refusedAt = d.UTC().Format(time.RFC3339Nano)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// Expired or revoked PAT: keep the entry, the user must log in online again.
		h.Store.SetNeedsLogin(e.UserID, true)
		h.Store.NoteAttempt(e.Seq, "401 from central: needs online login")
		slog.Warn("push: PAT rejected, user needs online login", "user", e.UserID)
		return pushResult{userBlocked: true}, nil
	case rerr != nil:
		// Central may have imported it: the resend updates.
		return w.noAnswer(ctx, e, fmt.Sprintf("central returned %d, cut off: %v", resp.StatusCode, rerr), nil, refuse)
	case resp.StatusCode > 500 || resp.StatusCode == http.StatusRequestTimeout:
		return w.noAnswer(ctx, e, fmt.Sprintf("central returned %d", resp.StatusCode), nil, refuse)
	case onTheWay(resp.StatusCode):
		h.Store.NoteAttempt(e.Seq, fmt.Sprintf("central returned %d", resp.StatusCode))
		return pushResult{stop: true}, nil
	}
	// A plain 500 is central failing on this import (a bug or a lock its payload trips),
	// not central or the way to it down (502-504): the entries after it go on, those
	// that depend on it wait (DependsOnSeq), and it is refused after a day as below.
	failed := resp.StatusCode == http.StatusInternalServerError
	var persisted map[string]bool
	var errsByUID map[string][]tracker.ErrorReport
	perr := fmt.Errorf("central returned %d", resp.StatusCode)
	if !failed {
		persisted, errsByUID, perr = h.API().TrackerResult(resp.StatusCode, rb)
	}
	if perr != nil {
		// Not an import report (a proxy's page, say): it says nothing about the saves,
		// so they are tried again. After a day of such answers the entry is refused, so
		// it does not hold up the saves after it for ever, and a manager sees why. As in
		// noAnswer, only time in which central answers other requests counts: a central
		// without its database may answer 500 to everything.
		others, refuse, err := w.failsOn(ctx, e, perr.Error())
		if err != nil {
			return pushResult{}, err
		}
		if !refuse {
			return pushResult{stop: !failed || !others, answered: failed}, nil
		}
		msg := (&central.HTTPError{Status: resp.StatusCode, Body: rb}).Error()
		for _, it := range send {
			if err := w.reject(e, it, refusal.Reason{Message: msg}, refusedAt); err != nil {
				return pushResult{}, err
			}
		}
		return pushResult{}, finish(perr.Error())
	}
	for _, it := range send {
		if persisted[it.UID] {
			if err := h.Refusals.Accepted(e.Seq, it); err != nil {
				return pushResult{}, err
			}
			continue
		}
		why := refusal.Reason{Message: "not persisted by central", Reports: errsByUID[it.UID]}
		if len(why.Reports) > 0 {
			why.Message = why.Reports[0].Message
		} else {
			for _, p := range refusal.Parents(it) {
				if len(errsByUID[p]) > 0 || (!persisted[p] && slices.ContainsFunc(send, func(x *tracker.Item) bool { return x.UID == p })) {
					why = refusal.Blocked(p)
					break
				}
			}
		}
		if err := w.reject(e, it, why, refusedAt); err != nil {
			return pushResult{}, err
		}
	}
	return pushResult{answered: true}, finish("")
}

// loginWait is how long the saves of a user central stopped accepting wait for that
// user to log in online again. After that they are refused: a user disabled or deleted
// on central never logs in again, and a hub manager can resend them as another user.
const loginWait = 7 * 24 * time.Hour

// failingRefusedAfter is how long an entry central fails on (a plain 500, an answer
// that is no import report, or none) is tried again before it is refused.
const failingRefusedAfter = 24 * time.Hour

// authorGone reports whether the user has needed an online login for loginWait.
func (w *Worker) authorGone(userID int64) bool {
	u, _ := w.H.Store.UserByID(userID)
	return u != nil && u.NeedsLogin && u.NeedsLoginSince != "" && time.Since(store.ParseTime(u.NeedsLoginSince)) >= loginWait
}

// onTheWay: an answer from the way to central rather than about the request: a
// redirect (not followed), a timeout or a rate limit. Try again next cycle.
func onTheWay(status int) bool {
	return status/100 == 3 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

// --- issues (spec 11.2) -----------------------------------------------------------

// ReportIssues writes new issues to the central data store with the hub token.
// No patient attribute values are included. The author's username is, so a supervisor
// knows whom to tell, and the record's person, for a link to it in Capture (the
// Facility Hub app's hub page).
func (w *Worker) ReportIssues(ctx context.Context) error {
	h := w.H
	issues, err := h.Refusals.Unreported(500)
	if err != nil {
		return err
	}
	slices.Reverse(issues) // oldest first
	for _, is := range issues {
		var userUID, username string
		if u, _ := h.Store.UserByID(is.User); u != nil {
			userUID, username = u.UserUID, u.Username
		}
		reports := is.Why.Reports
		if reports == nil {
			reports = []tracker.ErrorReport{}
		}
		errBody := map[string]any{"message": tracker.OutgoingMessage(is.Why.Text(), reports),
			"errorReports": tracker.OutgoingReports(reports, w.sentValues(is))}
		payload := map[string]any{"hub_id": h.HubID(), "facility": h.Facility(), "user": userUID, "username": username, "objectUid": is.Object,
			"kind": is.Kind, "outboxSeq": is.OutboxSeq, "error": errBody, "createdAt": is.At}
		// An enrollment's or event's person ("" for an event programme's event): the app's
		// link to the record in Capture needs it to tell the two kinds of event apart.
		o, _ := h.Store.GetObject(is.Object)
		if o != nil && (is.Kind == store.KindEnrollment || is.Kind == store.KindEvent) {
			payload["trackedEntity"] = o.TE
		}
		if o != nil && o.SyncState == store.SyncSuperseded {
			// Central's version changed after the refusal: the hub shows central's, and
			// the refused change waits for a hub manager to resend or discard it.
			payload["superseded"] = true
		}
		key := fmt.Sprintf("%s-%d", h.HubID(), is.ID)
		err := h.Central.JSON(ctx, "POST", "/api/dataStore/facility-hub-issues/"+key, payload, h.HubAuth(), nil)
		if central.Status(err) == http.StatusConflict {
			// Reported before: reported again because it was superseded since.
			err = h.Central.JSON(ctx, "PUT", "/api/dataStore/facility-hub-issues/"+key, payload, h.HubAuth(), nil)
		}
		if err != nil {
			return fmt.Errorf("report issue %d: %w", is.ID, err)
		}
		h.Refusals.Reported(is.ID)
	}
	return w.clearResolvedIssues(ctx)
}

// clearResolvedIssues removes issues that are no longer open (sent again and accepted,
// or discarded) from central's dataStore and from the hub:
// facility-hub-issues then holds what is stuck now, not every refusal ever, and stays
// usable (docs/FINDINGS.md, dataStore measured).
func (w *Worker) clearResolvedIssues(ctx context.Context) error {
	h := w.H
	closed, err := h.Refusals.Closed()
	if err != nil {
		return err
	}
	for _, c := range closed {
		id := c.ID
		if c.Reported {
			key := fmt.Sprintf("%s-%d", h.HubID(), id)
			err := h.Central.JSON(ctx, "DELETE", "/api/dataStore/facility-hub-issues/"+key, nil, h.HubAuth(), nil)
			if err != nil && central.Status(err) != http.StatusNotFound {
				return fmt.Errorf("clear resolved issue %d: %w", id, err)
			}
		}
		if err := h.Refusals.Drop(id); err != nil {
			return err
		}
	}
	return nil
}

// sentValues are the values the hub sent with an issue's object, for masking central's
// messages: an aggregate edit's, or a tracker object's with its person's and
// enrollment's, which central may quote too.
func (w *Worker) sentValues(is *refusal.Refusal) []string {
	if is.Kind == store.OutboxAggregate {
		// Only what was entered: the edit's identifiers are metadata.
		var ed aggregate.Edit
		if is.Why.Edit != nil {
			ed = *is.Why.Edit
		}
		m := tracker.M{"by": ed.By}
		for k, v := range map[string]*string{"value": ed.Value, "comment": ed.Comment} {
			if v != nil {
				m[k] = *v
			}
		}
		return tracker.SentValues(m)
	}
	var payloads []tracker.M
	// The save itself first: the hub's copy may hold other values (central's, once the
	// refusal is superseded) or be missing (a save put back from the USB stick, review O-04).
	if b, err := w.H.Store.OutboxPayload(is.OutboxSeq); err == nil {
		var p tracker.M
		if json.Unmarshal(b, &p) == nil {
			for _, it := range tracker.Flatten(p) {
				payloads = append(payloads, it.Data)
			}
		}
	}
	uids := []string{is.Object}
	for i := 0; i < len(uids); i++ {
		o, err := w.H.Store.GetObject(uids[i])
		if err != nil || o == nil {
			continue
		}
		var p tracker.M
		if json.Unmarshal(o.Payload, &p) == nil {
			payloads = append(payloads, p)
		}
		if i == 0 {
			for _, u := range []string{o.TE, o.Enrollment} {
				if u != "" && u != o.UID {
					uids = append(uids, u)
				}
			}
		}
	}
	return tracker.SentValues(payloads...)
}

// --- resending refusals (the Facility Hub app's retry instructions) ---------------

// retry is a resend instruction from the Facility Hub app (facility-hub-admin/retries).
// User, if given, is the hub user to send the saves as instead of their authors.
// Action "discard" throws the saves away instead (discard.go); "" or "resend" sends
// them again. Issue, if given, is one refused change's key in facility-hub-issues
// (<hub ID>-<n>) in place of a group: a key of another hub's names nothing here.
// OrgUnits, for a group, are the org units of the manager who asked: only hubs below
// them take it (review R-30a). At is when it was asked: a group takes only saves
// refused before then.
type retry struct {
	ID, Kind, Program, Code, At, User, Action, Issue string
	OrgUnits                                         []string
}

// forThisHub reports whether a group instruction is for this hub: its facility is
// below one of the instruction's org units. One without them is for no hub.
func forThisHub(r retry, facilityPath string) bool {
	return slices.ContainsFunc(r.OrgUnits, func(ou string) bool {
		return ou != "" && slices.Contains(strings.Split(facilityPath, "/"), ou)
	})
}

const (
	metaRetriesApplied    = "retries_applied"     // the retry IDs this hub has applied
	metaRetriesNotApplied = "retries_not_applied" // why it applied some of them not at all, by ID (JSON)
)

// applyRetries takes up the resend instructions a hub manager gave in the Facility Hub
// app after central was fixed: this hub's saves refused with that kind, programme and
// error code, and what they blocked, are sent again as their authors, or as the user
// the instruction names, once per instruction, when the hub first sees it. Central's
// new answer stands. A discard instruction throws the same saves away (discard.go).
func (w *Worker) applyRetries(ctx context.Context) error {
	h := w.H
	if !h.Approved() {
		return nil // no move key: no code to check (review R-07)
	}
	var raw json.RawMessage
	var v struct {
		Retries []retry `json:"retries"`
	}
	const kind = "facility-hub-admin/retries"
	err := h.Central.JSON(ctx, "GET", "/api/dataStore/"+kind, nil, h.HubAuth(), &raw)
	if central.Status(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	if len(v.Retries) == 0 {
		h.NoteUnsigned(kind, false)
		return nil
	}
	// Instructions can discard refused saves or resend them as someone else: only
	// signed for this hub, and nothing of an entry that is not (review R-07).
	if !h.Signed(kind, raw) {
		return nil
	}
	applied := slices.DeleteFunc(strings.Split(h.Store.Meta(metaRetriesApplied), ","), func(id string) bool { return id == "" })
	var notApplied map[string]string
	json.Unmarshal([]byte(h.Store.Meta(metaRetriesNotApplied)), &notApplied)
	kept := map[string]string{}
	var todo []retry
	// The applied set only grows: the app may briefly publish {} while it rewrites the
	// entry, and forgetting what was applied then would run old discards again.
	ids := slices.Clone(applied)
	for _, r := range v.Retries {
		if !slices.Contains(ids, r.ID) {
			ids = append(ids, r.ID)
		}
		if why, ok := notApplied[r.ID]; ok {
			kept[r.ID] = why
		}
		if !slices.Contains(applied, r.ID) {
			todo = append(todo, r)
		}
	}
	if len(todo) > 0 {
		open, err := h.Refusals.Open()
		if err != nil {
			return err
		}
		// picked: the open issues an instruction names (what they blocked goes along). A group
		// takes only saves refused before it was asked (review R-30a): a later refusal
		// was not what the manager looked at.
		picked := func(r retry) func(*refusal.Refusal) bool {
			at, _ := time.Parse(time.RFC3339Nano, r.At)
			return func(is *refusal.Refusal) bool {
				if r.Issue != "" {
					return r.Issue == fmt.Sprintf("%s-%d", h.HubID(), is.ID)
				}
				return is.Kind == r.Kind && is.Program == r.Program && is.Why.Codes()[r.Code] && store.ParseTime(is.At).Before(at)
			}
		}
		reassigned := false
		for _, r := range todo {
			if r.Issue == "" && !forThisHub(r, h.FacilityPath()) {
				slog.Info("retry from the Facility Hub app for other hubs' org units: not applied here", "id", r.ID, "orgUnits", r.OrgUnits)
				continue
			}
			switch r.Action {
			case "", "resend":
			case discardAction:
				why, err := w.discard(ctx, open.ToDiscard(picked(r)))
				if err != nil {
					return err
				}
				if why != "" {
					kept[r.ID] = why
					slog.Warn("discard from the Facility Hub app not applied in full", "id", r.ID, "reason", why)
				}
				continue
			default:
				kept[r.ID] = "unknown action " + r.Action
				continue
			}
			var as int64 // 0: as their authors
			if r.User != "" {
				u, err := h.Store.UserByName(r.User)
				if err != nil {
					return err
				}
				switch {
				case u == nil:
					kept[r.ID] = "user " + r.User + " is not known on this hub"
				case u.CannotPush():
					kept[r.ID] = "user " + r.User + " cannot send: they must log in online on this hub first"
				default:
					as = u.ID
				}
				if as == 0 {
					slog.Warn("retry from the Facility Hub app not applied", "id", r.ID, "reason", kept[r.ID])
					continue
				}
			}
			var resend []*refusal.Refusal
			for _, is := range open.With(picked(r)) {
				if is.Kind == store.OutboxAggregate && w.aggregateReplaced(is) {
					// A later change of the cell reached central: sending this edit
					// again would undo it. It is done, and its issue closes.
					h.Store.FinishOutbox(is.OutboxSeq, store.OutboxSynced, "replaced by a later change")
					continue
				}
				resend = append(resend, is)
			}
			n, err := h.Refusals.Resend(resend, as)
			if err != nil {
				return err
			}
			reassigned = reassigned || (as != 0 && n > 0)
			slog.Info("retry from the Facility Hub app", "id", r.ID, "as", r.User, "changes", len(resend), "entries", n)
		}
		if reassigned {
			// Saves sent as another user get central's answer to that user: their old
			// issues go, so a refusal comes back with central's reason.
			if err := w.clearResolvedIssues(ctx); err != nil {
				return err
			}
		}
	}
	b, _ := json.Marshal(kept)
	h.Store.SetMeta(metaRetriesNotApplied, string(b))
	h.Store.SetMeta(metaRetriesApplied, strings.Join(ids, ","))
	return nil
}
