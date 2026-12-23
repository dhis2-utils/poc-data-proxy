package e2e

// What a hub restored from its USB stick does with the saves it puts back (reviews
// O-03, O-04, O-16).

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
	"github.com/dhis2/facility-hub/internal/store"
)

// editSeeded is an offline edit of a person central already has.
func editSeeded(first string) map[string]any {
	return map[string]any{"trackedEntities": []any{map[string]any{"trackedEntity": "SeedTe00001", "trackedEntityType": fc.TET,
		"orgUnit": fc.Facility, "attributes": []any{map[string]any{"attribute": fc.AttrFirstName, "value": first}}}}}
}

// restoredEdit restores a hub with an offline edit of central's record; the first push
// fails (how) while the pull of the same cycle works. The next push must send the edit.
func restoredEdit(t *testing.T, how string) {
	e, _ := stickEnv(t, false)
	e.setup()
	a, b := e.web("nurse_a"), e.web("nurse_b")
	a.login()
	b.login()
	e.sync()
	e.app.Stick.Tick(context.Background())
	id := e.app.Hub.HubID()
	e.offline()
	b.json("POST", postSync, editSeeded("EditedOffline"), 200)
	e.app.Stick.Tick(context.Background())
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	e.web("nurse_a").login()
	switch how {
	case "503":
		e.central.FailPaths = map[string]int{"/api/tracker": 503}
		e.sync()
		e.central.FailPaths = nil
	case "401":
		e.central.RevokeTokensOf("nurse_b")
		e.sync()
		e.web("nurse_b").login()
	}
	e.sync()
	e.sync()
	got := fmt.Sprint(e.central.Object("SeedTe00001"))
	if !strings.Contains(got, "EditedOffline") {
		t.Errorf("central never got the restored save; it has %.300s", got)
	}
}

// The reason of a restored save's refusal goes to central without the patient's values,
// although central's message quotes them (review O-04).
func TestRestoredRefusalMasked(t *testing.T) {
	t.Run("registration", func(t *testing.T) {
		restoredRefusalMasked(t, newPatient("OwnTe000081", "OwnEn000081", "Amina", "MRN12345678", nil))
	})
	// The hub has no copy of its own of such an edit: only the save holds the value.
	t.Run("edit", func(t *testing.T) {
		restoredRefusalMasked(t, tesOf(personWith("SeedTe00001", "Amina", "MRN12345678")))
	})
}

func restoredRefusalMasked(t *testing.T, save map[string]any) {
	e, _ := stickEnv(t, false)
	var mu sync.Mutex
	var bodies []string
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/dataStore/facility-hub-issues") {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(b))
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		e.central.ServeHTTP(w, r)
	})
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.app.Stick.Tick(context.Background())
	id := e.app.Hub.HubID()
	e.offline()
	// A national ID shaped like a UID: only sentValues masks it.
	e.central.Seed("CentralTe81", "CentralEn81", "Other", "MRN12345678", nil)
	a.json("POST", postSync, save, 200)
	e.app.Stick.Tick(context.Background())
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	e.web("nurse_a").login()
	e.sync()
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("no issue was reported")
	}
	for _, b := range bodies {
		if strings.Contains(b, "MRN12345678") {
			t.Error("a patient's value left the hub")
		}
	}
}

// The issues of the lost disk stay on central as they were: the restored hub's refusals
// get new numbers (review O-16).
func TestIssueNumbersNotReusedAfterRestore(t *testing.T) {
	e, _ := stickEnv(t, false)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	refused := func(n string) {
		e.offline()
		e.central.Seed("CentralTe8"+n, "CentralEn8"+n, "Other", "NAT-818"+n, nil)
		a.json("POST", postSync, newPatient("OwnTe00008"+n, "OwnEn00008"+n, "Amina", "NAT-818"+n, nil), 200)
		e.online()
		e.sync()
	}
	show := func() map[string]string {
		out := map[string]string{}
		for _, k := range e.central.DataStoreKeys("facility-hub-issues") {
			out[k[strings.LastIndex(k, "-")+1:]] = fmt.Sprint(e.central.DataStoreValue("facility-hub-issues", k)["objectUid"])
		}
		return out
	}
	refused("1")
	before := show()
	e.app.Stick.Tick(context.Background())
	id := e.app.Hub.HubID()
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	a = e.web("nurse_a")
	a.login()
	e.sync()
	refused("2")
	after := show()
	for k, o := range before {
		if after[k] != o {
			t.Errorf("issue %s of the lost change to %s is now %q", k, o, after[k])
		}
	}
}

// A registration put back from the stick is on the hub again before the push, and when
// central refuses it, it is on the hub's and central's lists (review O-04).
func TestRestoredSaveRefusedIsReported(t *testing.T) {
	e, _, id := stickWithSaves(t)
	e.central.Seed("OtherTe0075", "OtherEn0075", "Other", "NAT-5151", nil) // the same national ID, on central
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	a := e.web("nurse_a")
	a.login()
	h := e.app.Hub
	if o := h.Index.Get("StickTe0001"); o == nil || o.SyncState != store.SyncPending || attrOf(o.Data, fc.AttrNationalI) != "NAT-5151" {
		t.Errorf("the restored registration is not on the hub as pending: %+v", o)
	}
	e.app.Hub.Monitor.Probe(context.Background(), e.cSrv.URL)
	e.sync()
	e.sync()
	if e.central.Object("StickTe0001") != nil {
		t.Fatal("central took it")
	}
	if h.Store.CountIssues() == 0 || len(issueKeys(e)) == 0 {
		t.Errorf("the refused save is not on both lists: %d issues on the hub, %d on central", h.Store.CountIssues(), len(issueKeys(e)))
	}
	if o := h.Index.Get("StickTe0001"); o == nil || o.SyncState != store.SyncRejected {
		t.Errorf("the hub's copy is not marked refused: %+v", o)
	}
}

// A save partly refused and waiting again (one object resent) when the disk died: what
// stayed refused is on the hub's list again after the restore, under the same number as
// on central, and a Resend sends it (review O-04).
func TestRestoredSaveKeepsItsRefusals(t *testing.T) {
	e, _ := stickEnv(t, false)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.app.Stick.Tick(context.Background())
	id := e.app.Hub.HubID()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, twoRegistrations(), 200)
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = false
	e.online()
	e.sync()
	retry(e, "r-1", groupWith(e, "E1095"))
	e.central.FailImportsOf = map[string]int{"RacEv000002": 503}
	e.sync()
	e.app.Stick.Tick(context.Background())
	issueOf := func() string {
		for _, k := range issueKeys(e) {
			if e.central.DataStoreValue("facility-hub-issues", k)["objectUid"] == "RacTe000001" {
				return k
			}
		}
		return ""
	}
	before := issueOf()
	e.central.FailImportsOf = nil
	e.central.Users["nurse_a"].StageWrite[fc.Stage2] = true
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	e.web("nurse_a").login()
	for _, uid := range []string{"RacTe000001", "RacEn000001"} {
		if o := e.app.Hub.Index.Get(uid); o == nil || o.SyncState != store.SyncRejected {
			t.Errorf("%s is not on the restored hub as refused: %+v", uid, o)
		}
	}
	e.sync()
	e.sync()
	if e.central.Object("RacEv000002") == nil {
		t.Error("the object that waited is not on central")
	}
	if got := issueOf(); before == "" || got != before {
		t.Errorf("the person's issue on central is %q, was %q", got, before)
	}
	g := groupWith(e, "E1064")
	if g == nil {
		t.Fatalf("the refused person is on no list of the restored hub: %v\n%s", refusedGroups(e), outboxSummary(e))
	}
	e.central.SetAttribute("OtherTe0099", fc.AttrNationalI, "NAT-0000")
	retry(e, "r-2", g)
	e.sync()
	e.sync()
	if e.central.Object("RacTe000001") == nil || e.central.Object("RacEn000001") == nil || len(issueKeys(e)) != 0 {
		t.Errorf("after the resend: person %v, enrollment %v, issues on central %v", e.central.Object("RacTe000001") != nil,
			e.central.Object("RacEn000001") != nil, issueKeys(e))
	}
}

func TestRestoredEditSentAfter503(t *testing.T) { restoredEdit(t, "503") }
func TestRestoredEditSentAfter401(t *testing.T) { restoredEdit(t, "401") }

// One save the stick no longer reads does not keep the others from being restored
// (review O-36). A folder stands for it: it cannot be read as a file either.
func TestRestoreSkipsUnreadableSave(t *testing.T) {
	e, usb, id := stickWithSaves(t)
	e.diskDies()
	if err := os.Mkdir(filepath.Join(usb, "facility-hub", id, "outbox", "bad-sector.rec"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.restoreFromStick(id, "nurse_a", fc.Password)
	e.web("nurse_a").login()
	e.sync()
	if e.app.Hub.HubID() != id || e.central.Object("StickTe0001") == nil {
		t.Errorf("the readable save did not reach central after the restore")
	}
}

// The author's fix of one field of a restored edit central refused: the hub's copy is
// central's, pulled before the refusal, and the refused values go along all the same.
func TestFixOfRestoredRefusalCarriesItsValues(t *testing.T) {
	e, _ := stickEnv(t, false)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.app.Stick.Tick(context.Background())
	id := e.app.Hub.HubID()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("SeedTe00001", "Corrected", "NAT-9090")), 200)
	e.app.Stick.Tick(context.Background())
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	a = e.web("nurse_a")
	a.login()
	e.central.FailPaths = map[string]int{"/api/tracker": 503}
	e.sync()
	e.central.FailPaths = nil
	e.sync()
	e.sync()
	fixNationalID(e, a, "SeedTe00001")
}

// A restored edit that central refuses is on the hub's list and on central's, and stays
// there, although a pull has made the hub's copy central's: the save says that it is
// refused, not the copy (review O-04).
func TestRestoredEditRefusedStaysListed(t *testing.T) {
	e, _ := stickEnv(t, false)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	e.app.Stick.Tick(context.Background())
	id := e.app.Hub.HubID()
	e.offline()
	e.central.Seed("OtherTe0099", "OtherEn0099", "Other", "NAT-9090", nil)
	a.json("POST", postSync, tesOf(personWith("SeedTe00001", "Corrected", "NAT-9090")), 200)
	e.app.Stick.Tick(context.Background())
	e.diskDies()
	e.restoreFromStick(id, "nurse_a", fc.Password)
	e.web("nurse_a").login()
	for i := range 3 {
		e.sync()
		if n, c := e.app.Hub.Store.CountIssues(), len(issueKeys(e)); n != 1 || c != 1 {
			t.Errorf("cycle %d: %d refusals on the hub, %d on central, want 1 on each", i, n, c)
		}
	}
}
