package e2e

import (
	"strings"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// A person list for one program, filtered or ordered by an attribute of another
// program, is refused, as DHIS2 2.43.3 refuses it (400 E1003; play 2.43.3, 8 December
// 2026): online by central, offline by the hub. Filters are checked before orders.
func TestListRefusesAnotherProgramsAttribute(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("PgTe0000004", "PgEnTb00004", "Mariama", "NAT-7701", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()

	list := "/api/tracker/trackedEntities?program=" + fc.Program + "&orgUnits=" + fc.Facility + "&fields=trackedEntity&"
	cases := []struct{ query, want string }{
		{"filter=" + fc.AttrHIVID + ":eq:HIV-1", "cannot be used to filter"},
		{"order=" + fc.AttrHIVID + ":desc", "cannot be used to order by"},
		{"order=" + fc.AttrHIVID + ":desc&filter=" + fc.AttrHIVID + ":like:H", "cannot be used to filter"},
	}
	for _, online := range []bool{true, false} {
		if !online {
			e.offline()
		}
		for _, c := range cases {
			st, body := a.do("GET", list+c.query, nil)
			want := "Tracked entity attribute '" + fc.AttrHIVID + "' " + c.want + ", it is not an attribute of program '" +
				fc.Program + "' or its tracked entity type."
			if st != 400 || !strings.Contains(string(body), want) || !strings.Contains(string(body), "E1003") {
				t.Errorf("online %v, %s: %d %.300s", online, c.query, st, body)
			}
		}
		// The program's own attributes and the type's still filter and order.
		if st, body := a.do("GET", list+"filter="+fc.AttrTBID+":like:TB&order="+fc.AttrFirstName+":asc", nil); st != 200 {
			t.Errorf("online %v, a filter on the program's own attribute: %d %.300s", online, st, body)
		}
		// Event lists filtered on the person's attributes (Android's filterAttributes):
		// 2.43.3 refuses another program's attribute the same way (synthetic, 8 December).
		// Offline only: the test central lists no tracker program's events; the live
		// oracle checks central.
		if online {
			continue
		}
		events := "/api/tracker/events?program=" + fc.Program + "&orgUnit=" + fc.Facility + "&fields=event&filterAttributes="
		st, body := a.do("GET", events+fc.AttrHIVID+":eq:HIV-1", nil)
		want := "Tracked entity attribute '" + fc.AttrHIVID + "' cannot be used to filter, it is not an attribute of program '" +
			fc.Program + "' or its tracked entity type."
		if st != 400 || !strings.Contains(string(body), want) || !strings.Contains(string(body), "E1003") {
			t.Errorf("online %v, events filtered on another program's attribute: %d %.300s", online, st, body)
		}
		if st, body := a.do("GET", events+fc.AttrTBID+":like:TB", nil); st != 200 {
			t.Errorf("online %v, events filtered on the program's own attribute: %d %.300s", online, st, body)
		}
	}
}
