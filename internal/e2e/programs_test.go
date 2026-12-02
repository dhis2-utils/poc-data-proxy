package e2e

import (
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// A person's program attribute changed offline under the person shows the new value
// in the reads that show it: the person with the program, and the enrollment. The
// hub also holds the enrollment's copy from central, with the old value; the change
// is newer.
func TestOfflineAttributeEditShowsInEachRead(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("PgTe0000002", "PgEnTb00002", "Hawa", "NAT-7501", nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()

	e.offline()
	a.json("POST", "/api/tracker?async=false", map[string]any{"trackedEntities": []any{map[string]any{
		"trackedEntity": "PgTe0000002", "trackedEntityType": fc.TET, "orgUnit": fc.Facility,
		"attributes": []any{map[string]any{"attribute": fc.AttrNationalI, "value": "NAT-7599"}}}}}, 200)

	nat := func(path string) string {
		t.Helper()
		got := a.json("GET", path, nil, 200)
		for _, x := range got["attributes"].([]any) {
			if m := x.(map[string]any); m["attribute"] == fc.AttrNationalI {
				return m["value"].(string)
			}
		}
		return ""
	}
	for _, path := range []string{
		"/api/tracker/trackedEntities/PgTe0000002?program=" + fc.Program + "&fields=attributes",
		"/api/tracker/enrollments/PgEnTb00002?fields=attributes",
	} {
		if got := nat(path); got != "NAT-7599" {
			t.Errorf("%s: national ID %q, want the offline NAT-7599", path, got)
		}
	}
}
