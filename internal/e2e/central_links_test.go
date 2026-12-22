package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// A link to central inside data reaches an app as it was entered, so that the app's
// next save does not put the hub's address on central (review O-23): in an event's data
// value and in a data store entry, even in a field DHIS2 uses for its own links.
func TestCentralLinkInDataIsNotChanged(t *testing.T) {
	e := newEnv(t)
	link := e.cSrv.URL + "/api/documents/abc/data"
	e.central.Seed("LinkTe00001", "LinkEn00001", "Lin", "NAT-7301", map[string]string{"LinkEv00001": fc.Stage1})
	entry, _ := json.Marshal(map[string]any{"guide": link, "href": link, "n": 1})
	e.central.SetDataStoreValue("my-app", "settings", entry)
	e.setup()
	c := e.web("hub_admin")
	c.login()

	ev := event("LinkEv00001", "LinkEn00001", fc.Stage1)
	ev["events"].([]any)[0].(map[string]any)["dataValues"] = []any{map[string]any{"dataElement": "DeWeight001", "value": link}}
	c.json("POST", postSync, ev, 200)
	got := c.json("GET", "/api/tracker/events/LinkEv00001?fields=*", nil, 200)
	if vals := uids(got["dataValues"], "value"); len(vals) != 1 || vals[0] != link {
		t.Errorf("the data value reads %v, central holds %s", vals, link)
	}

	settings := c.json("GET", "/api/dataStore/my-app/settings", nil, 200)
	if settings["guide"] != link || settings["href"] != link {
		t.Errorf("the entry reads %v, central holds %s", settings, link)
	}
	settings["n"] = 2
	if st, b := c.do("PUT", "/api/dataStore/my-app/settings", settings); st/100 != 2 {
		t.Fatalf("write back: %d %s", st, b)
	}
	if v := string(e.central.DataStore["my-app"]["settings"]); strings.Count(v, link) != 2 {
		t.Errorf("central now holds %s", v)
	}
}

// DHIS2's own links still lead to the hub: an app follows a pager's nextPage.
func TestPagerLinksLeadToTheHub(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("LinkTe00002", "LinkEn00002", "Lin", "NAT-7302", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	got := a.json("GET", "/api/tracker/trackedEntities?program="+fc.Program+"&orgUnits="+fc.Facility+"&pageSize=1&page=1", nil, 200)
	pager, _ := got["pager"].(map[string]any)
	if next, _ := pager["nextPage"].(string); !strings.HasPrefix(next, e.srv.URL+"/api/tracker/") {
		t.Errorf("nextPage %q does not lead to the hub at %s", next, e.srv.URL)
	}
}
