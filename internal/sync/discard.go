package sync

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/central"
	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/refusal"
	"github.com/dhis2/facility-hub/internal/store"
	"github.com/dhis2/facility-hub/internal/tracker"
)

// discardAction is a retry instruction's action that throws refused saves away.
const discardAction = "discard"

// discard throws away refused saves a hub manager discarded in the Facility Hub app,
// for a change on central that the waiting data does not fit, or a duplicate. For each
// refused tracker object the hub reads central's version by UID, as the object's
// author, and keeps that. Where central has none and never had (a refused
// registration: created here, never accepted), it keeps a tombstone, so Android's next
// download drops the record. Any other object central does not show is kept refused:
// central answers 404 alike for a record it deleted and for one the author may not
// see (review R-47), and a tombstone would take a live record from every user. Real
// deletions reach the hub by the pull and closeMoot. A registration refused with
// NO_ANSWER is kept too, since central may have taken it: a Resend gets its answer. The
// tombstone's update time is the hub's now, in central's time, so that download
// includes it. The refused outbox entries are marked discarded, and their issues close at the next report. An aggregate edit's
// entry is marked discarded only: the stored form left the edit out at the refusal.
// A superseded save (central's version changed after the refusal) keeps the copy it
// has, which is central's; so does an object the hub holds as central's. One with a
// later save still waiting keeps the copy that save made, and one central never had
// that another save still holds as refused stays refused, for that one. The person of
// a discarded enrollment gets central's attribute values again (takeBackAttributes).
// It returns why some saves were not discarded ("" when all were).
func (w *Worker) discard(ctx context.Context, issues []*refusal.Refusal) (string, error) {
	h := w.H
	author := map[string]int64{} // by object: the author of its newest refusal
	for _, is := range issues {  // newest first
		if _, ok := author[is.Object]; !ok && !is.Edit() {
			author[is.Object] = is.User
		}
	}
	// Central may have taken a save it gave no answer to.
	unanswered := map[string]bool{}
	for _, is := range issues {
		if is.Why.Codes()[tracker.NoAnswerCode] {
			unanswered[is.Object] = true
		}
	}
	var why []string
	done := map[string]bool{}
	byAuthor := map[int64][]*tracker.Obj{}
	for uid, a := range author {
		o := h.Index.Get(uid)
		waits, err := h.Store.SaveWaits(uid)
		if err != nil {
			return "", err
		}
		other, err := h.Refusals.KeepsOther(uid, issues)
		if err != nil {
			return "", err
		}
		stays := waits || (other && h.Store.NeverOnCentral(uid))
		if o != nil && o.SyncState == store.SyncRejected && !stays {
			byAuthor[a] = append(byAuthor[a], o)
			continue
		}
		done[uid] = true // only the refusal closes
		slog.Info("refused save discarded", "uid", uid, "copyKept", true)
	}
	for _, a := range slices.Sorted(maps.Keys(byAuthor)) {
		objs := byAuthor[a]
		name := fmt.Sprint(a)
		if u, _ := h.Store.UserByID(a); u != nil {
			name = u.Username
		}
		auth, err := h.UpstreamAuth(a)
		if err != nil {
			why = append(why, fmt.Sprintf("%d refused saves of %s kept: they must log in online on this hub first", len(objs), name))
			continue
		}
		have, failed, err := w.centralVersions(ctx, auth, objs)
		if err != nil {
			return "", err
		}
		var keep, gavePerson []*tracker.Obj
		for _, o := range objs {
			if failed[o.UID] == "" && have[o.UID] == nil && !(o.Origin == store.OriginLocal && h.Store.NeverOnCentral(o.UID)) {
				failed[o.UID] = "central does not show this record to " + name + ": deleted, or no access"
			} else if failed[o.UID] == "" && have[o.UID] == nil && unanswered[o.UID] {
				failed[o.UID] = "central gave this save no answer and does not show the record to " + name +
					", but may have it: resend it first"
			}
			gave := w.gaveAttributes(o)
			if gave && failed[o.UID] == "" && have[o.TE] == nil {
				failed[o.UID] = "central does not show its person to " + name + ": deleted, or no access"
			}
			if failed[o.UID] != "" {
				why = append(why, fmt.Sprintf("%s %s kept: %s", o.Kind, o.UID, failed[o.UID]))
				continue
			}
			keep = append(keep, o)
			if gave {
				gavePerson = append(gavePerson, o)
			}
			slog.Info("refused save discarded", "uid", o.UID, "kind", o.Kind, "central", have[o.UID] != nil)
		}
		if err := w.replaceRefused(a, keep, have); err != nil {
			return "", err
		}
		for _, o := range gavePerson {
			if err := w.takeBackAttributes(a, o, have[o.TE]); err != nil {
				return "", err
			}
		}
		for _, o := range keep {
			done[o.UID] = true
		}
	}
	if err := h.Refusals.Discarded(slices.DeleteFunc(slices.Clone(issues), func(is *refusal.Refusal) bool {
		return !is.Edit() && !done[is.Object]
	})); err != nil {
		return "", err
	}
	return strings.Join(why, "; "), nil
}

// replaceRefused replaces the hub's refused copies of objs, saved by author, with
// central's versions in have, or with a tombstone where have has none. Each gets the
// hub's now, in central's time, as its update time, so Android's next incremental
// download includes it.
func (w *Worker) replaceRefused(author int64, objs []*tracker.Obj, have map[string]tracker.M) error {
	h := w.H
	if len(objs) == 0 {
		return nil
	}
	replaced := map[string]bool{}
	var items []*tracker.Item
	now := h.CentralTime(time.Now())
	for _, o := range objs {
		data := have[o.UID]
		if data == nil {
			data = h.Index.Full(o) // a tombstone of the hub's copy
			data["deleted"] = true
		}
		data["updatedAt"] = now
		replaced[o.UID] = true
		items = append(items, &tracker.Item{Kind: o.Kind, UID: o.UID, Data: data})
	}
	_, err := h.StoreCentral(author, tracker.Flat(items), core.Answer{From: core.Discarded, Objects: replaced})
	return err
}

// gaveAttributes reports whether the hub's copy of the person has the attribute values
// sent under this refused enrollment (tracker.Importer). A person with a change of
// their own, waiting or refused, is left out: that change decides their copy.
func (w *Worker) gaveAttributes(o *tracker.Obj) bool {
	if attrs, _ := w.H.Index.Full(o)["attributes"].([]any); o.Kind != store.KindEnrollment || len(attrs) == 0 {
		return false
	}
	p := w.H.Index.Get(o.TE)
	return p != nil && !p.Deleted && (p.SyncState == store.SyncSynced || p.SyncState == store.SyncSuperseded)
}

// takeBackAttributes gives the person of a discarded enrollment central's values of the
// program's attributes again (review O-18). No pull may bring them, as nothing changed
// on central, and searches and the unique check would go on using the refused ones.
// person is central's version, read with the enrollment.
func (w *Worker) takeBackAttributes(author int64, o *tracker.Obj, person tracker.M) error {
	person["updatedAt"] = w.H.CentralTime(time.Now()) // for Android's next download, as replaceRefused
	_, err := w.H.StoreCentral(author, tracker.Flat([]*tracker.Item{{Kind: store.KindTrackedEntity, UID: o.TE, Data: person}}),
		core.Answer{From: core.Discarded, Program: o.Program})
	return err
}

// goneCodes are central's refusals of a change to an object it has deleted: event,
// enrollment, person and relationship "already deleted and cannot be modified".
var goneCodes = []string{"E1082", "E1113", "E1114", "E4017"}

// closeMoot closes the refusals that nobody can fix: central refused the change
// because it has deleted the object, and a deletion cannot be undone in DHIS2
// (checked on 2.42 and 2.43). The hub turns its copy into a tombstone, with what the
// change blocked, as a discard does for a record central does not have: offline the
// record leaves the lists, and Android's next download marks it deleted. The outbox
// entries are marked discarded (kept SentOutboxKept, then pruned), and the issues
// close, here and in facility-hub-issues.
func (w *Worker) closeMoot(ctx context.Context) error {
	h := w.H
	open, err := h.Refusals.Open()
	if err != nil {
		return err
	}
	moot := open.With(func(is *refusal.Refusal) bool {
		codes := is.Why.Codes()
		return is.Kind != store.OutboxAggregate && slices.ContainsFunc(goneCodes, func(c string) bool { return codes[c] })
	})
	if len(moot) == 0 {
		return nil
	}
	byAuthor := map[int64][]*tracker.Obj{}
	gone := map[string]bool{}
	for _, is := range moot { // newest first: an object goes with its newest refusal's author
		if gone[is.Object] || is.Edit() {
			continue
		}
		o := h.Index.Get(is.Object)
		if o != nil && o.SyncState == store.SyncPending {
			continue // a later save of it waits: central's answer to that one closes both
		}
		gone[is.Object] = true
		if o != nil && !o.Deleted {
			byAuthor[is.User] = append(byAuthor[is.User], o)
		}
	}
	for _, a := range slices.Sorted(maps.Keys(byAuthor)) {
		if err := w.replaceRefused(a, byAuthor[a], nil); err != nil {
			return err
		}
		for _, o := range byAuthor[a] {
			slog.Info("refused change closed: deleted on central", "uid", o.UID, "kind", o.Kind, "user", a)
		}
	}
	// Whatever else is refused of an object that is gone goes with it.
	if err := h.Refusals.Discarded(slices.DeleteFunc(slices.Clone(open.All), func(is *refusal.Refusal) bool {
		return is.Edit() || !gone[is.Object]
	})); err != nil {
		return err
	}
	return w.clearResolvedIssues(ctx)
}

// centralVersions reads central's versions of these objects by UID, as auth: each
// person once per programme the hub holds them in (central gives a programme's
// attributes with the programme only), with their enrollments and events, and each
// event of an event programme and each relationship alone. have holds the versions
// found, without their children (a child missing from its person's answer is not shown
// to auth, as a 404 is not); failed says why an object could not be read.
func (w *Worker) centralVersions(ctx context.Context, auth central.Auth, objs []*tracker.Obj) (have map[string]tracker.M,
	failed map[string]string, err error) {
	h := w.H
	have, failed = map[string]tracker.M{}, map[string]string{}
	type read struct{ te, program string }
	reads := map[read][]string{} // the objects each read answers for
	var alone []*tracker.Obj
	for _, o := range objs {
		switch {
		case o.Kind == store.KindTrackedEntity:
			programs := map[string]bool{}
			for _, en := range h.Index.EnrollmentsOf(o.UID) {
				if en.Program != "" {
					programs[en.Program] = true
				}
			}
			if len(programs) == 0 {
				programs[""] = true
			}
			for p := range programs {
				reads[read{o.UID, p}] = append(reads[read{o.UID, p}], o.UID)
			}
		case o.Kind == store.KindEnrollment && o.TE != "",
			o.Kind == store.KindEvent && o.Enrollment != "" && o.TE != "":
			reads[read{o.TE, o.Program}] = append(reads[read{o.TE, o.Program}], o.UID)
		default:
			alone = append(alone, o)
		}
	}
	get := func(path string, out *tracker.M) (int, error) {
		err := h.Central.JSON(ctx, "GET", path, nil, auth, out)
		if st := central.Status(err); st != 0 {
			return st, nil
		}
		if err != nil {
			return 0, err
		}
		return http.StatusOK, nil
	}
	for r, uids := range reads {
		q := url.Values{"fields": {"*,enrollments[*,events[*]],relationships[*]"}}
		if r.program != "" {
			q.Set("program", r.program)
		}
		var te tracker.M
		st, err := get("/api/tracker/trackedEntities/"+r.te+"?"+q.Encode(), &te)
		if err != nil {
			return nil, nil, err
		}
		switch st {
		case http.StatusOK:
			for _, it := range tracker.Flatten(tracker.M{"trackedEntities": []any{te}}) {
				if it.Kind == store.KindTrackedEntity && have[it.UID] != nil {
					have[it.UID] = tracker.Merge(have[it.UID], it.Data) // another programme's attributes
				} else {
					have[it.UID] = it.Data
				}
			}
		case http.StatusNotFound:
		default:
			for _, u := range uids {
				failed[u] = fmt.Sprintf("central answered %d to reading person %s", st, r.te)
			}
		}
	}
	for _, o := range alone {
		path := "/api/tracker/events/" + o.UID
		if o.Kind == store.KindRelationship {
			path = "/api/tracker/relationships/" + o.UID
		}
		var m tracker.M
		st, err := get(path, &m)
		if err != nil {
			return nil, nil, err
		}
		switch st {
		case http.StatusOK:
			if items := tracker.Flatten(tracker.M{map[string]string{store.KindEvent: "events",
				store.KindRelationship: "relationships"}[o.Kind]: []any{m}}); len(items) > 0 {
				have[o.UID] = items[0].Data
			}
		case http.StatusNotFound:
		default:
			failed[o.UID] = fmt.Sprintf("central answered %d", st)
		}
	}
	return have, failed, nil
}
