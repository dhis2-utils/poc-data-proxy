package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// A value cleared on central is gone from the hub's copy once the hub has seen
// central's version: an online read through the hub, then the next pull. Central
// leaves a cleared value out of its answer (checked on 2.42.7.1 and 2.43.2.1, 2 December
// 2026), so a copy that keeps it, with central's updatedAt, is not central's version.
func TestOnlineReadDropsValuesClearedOnCentral(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("OrTe0000001", "OrEn0000001", "Olga", "NAT-7201", map[string]string{"OrEv0000001": fc.Stage1})
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()
	ev := event("OrEv0000001", "OrEn0000001", fc.Stage1)
	ev["events"].([]any)[0].(map[string]any)["dataValues"] = []any{map[string]any{"dataElement": "DeWeight001", "value": "70"}}
	a.json("POST", "/api/tracker?async=false", ev, 200)
	e.sync()

	// Someone clears the weight and the national ID on central, not through the hub.
	onCentral := func(payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", e.cSrv.URL+"/api/tracker?async=false", bytes.NewReader(b))
		req.SetBasicAuth("nurse_b", fc.Password)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("write on central: %v %v", err, res)
		}
		res.Body.Close()
	}
	cleared := event("OrEv0000001", "OrEn0000001", fc.Stage1)
	cleared["events"].([]any)[0].(map[string]any)["dataValues"] = []any{} // as central answers after a clear
	onCentral(cleared)
	onCentral(map[string]any{"trackedEntities": []any{map[string]any{"trackedEntity": "OrTe0000001", "trackedEntityType": fc.TET,
		"orgUnit": fc.Facility, "attributes": []any{map[string]any{"attribute": fc.AttrNationalI, "value": nil}}}}}) // a null value clears it

	// The nurse opens the record online, then the next pull runs.
	a.json("GET", "/api/tracker/events/OrEv0000001?fields=*", nil, 200)
	a.json("GET", "/api/tracker/trackedEntities/OrTe0000001?program="+fc.Program+"&fields=*", nil, 200)
	e.sync()

	e.offline()
	got := a.json("GET", "/api/tracker/events/OrEv0000001?fields=dataValues", nil, 200)
	if dvs, _ := got["dataValues"].([]any); len(dvs) != 0 {
		t.Errorf("offline, the event still has %v, cleared on central", dvs)
	}
	te := a.json("GET", "/api/tracker/trackedEntities/OrTe0000001?program="+fc.Program+"&fields=attributes", nil, 200)
	if slices.Contains(uids(te["attributes"], "attribute"), fc.AttrNationalI) {
		t.Errorf("offline, the person still has the national ID cleared on central: %v", te["attributes"])
	}
}
