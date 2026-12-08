package e2e

import (
	"encoding/json"
	"fmt"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// A person enrolled in two programs, whose attributes of both programs change on
// central, has both changes on the hub after one sync. Each program's pull fetches
// the person with that program's attributes only, so the first must not stand in for
// the second.
func TestPullOfEachProgramBringsItsAttributes(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("PgTe0000001", "PgEnTb00001", "Grace", "NAT-7401", nil)
	e.central.Enrol("PgTe0000001", "PgEnHiv0001", fc.ProgramHIV, nil)
	e.central.SetAttribute("PgTe0000001", fc.AttrTBID, "TB-0001")
	e.central.SetAttribute("PgTe0000001", fc.AttrHIVID, "HIV-0001")
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()

	attr := func(program, id string) string {
		t.Helper()
		got := a.json("GET", "/api/tracker/trackedEntities/PgTe0000001?program="+program+"&fields=attributes", nil, 200)
		for _, x := range got["attributes"].([]any) {
			if m := x.(map[string]any); m["attribute"] == id {
				return m["value"].(string)
			}
		}
		return ""
	}
	e.offline()
	if tb, hiv := attr(fc.Program, fc.AttrTBID), attr(fc.ProgramHIV, fc.AttrHIVID); tb != "TB-0001" || hiv != "HIV-0001" {
		t.Fatalf("after the first sync: TB ID %q, HIV ID %q", tb, hiv)
	}
	e.online()

	e.central.SetAttribute("PgTe0000001", fc.AttrTBID, "TB-0002")
	e.central.SetAttribute("PgTe0000001", fc.AttrHIVID, "HIV-0002")
	e.sync()
	e.offline()
	if tb, hiv := attr(fc.Program, fc.AttrTBID), attr(fc.ProgramHIV, fc.AttrHIVID); tb != "TB-0002" || hiv != "HIV-0002" {
		t.Errorf("after central changed both: TB ID %q, HIV ID %q; want TB-0002 and HIV-0002", tb, hiv)
	}
}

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

// A person transferred to another facility in one program only stays at the facility
// in the other. Offline, the hub answers as central does online: with each program,
// that program's enrollment and owner; after the transfer, the person with the program
// still owned here, and "needs connection" with the program owned elsewhere, where
// central refuses (FINDINGS.md, "Found by testing", 10).
func TestTransferInOneProgramOnly(t *testing.T) {
	e := newEnv(t)
	e.central.Seed("PgTe0000003", "PgEnTb00003", "Fatu", "NAT-7601", nil)
	e.central.Enrol("PgTe0000003", "PgEnHiv0003", fc.ProgramHIV, nil)
	e.setup()
	a := e.web("nurse_a")
	a.login()
	e.sync()

	read := func(program string) (int, string) {
		t.Helper()
		st, body := a.do("GET", "/api/tracker/trackedEntities/PgTe0000003?program="+program+"&fields=enrollments,programOwners", nil)
		var p struct {
			Enrollments   []struct{ Enrollment, Program string }
			ProgramOwners []struct{ OrgUnit, Program string }
		}
		json.Unmarshal(body, &p)
		return st, fmt.Sprintf("enrollments %v, owners %v", p.Enrollments, p.ProgramOwners)
	}
	compare := func(when string, offlineStatus map[string]int) {
		t.Helper()
		for _, program := range []string{fc.Program, fc.ProgramHIV} {
			cst, central := read(program) // online: central's answer
			e.offline()
			hst, hub := read(program)
			e.online()
			want := cst
			if s, ok := offlineStatus[program]; ok {
				want = s
			}
			if hst != want || (hst == 200 && hub != central) {
				t.Errorf("%s, program %s: central answers %d %s; the hub offline %d %s", when, program, cst, central, hst, hub)
			}
		}
	}
	compare("before the transfer", nil)

	e.central.TransferIn("PgTe0000003", fc.ProgramHIV, fc.OtherFacility)
	e.app.Hub.Cfg.OwnershipCheckInterval = 0 // the hourly ownership check, now
	e.sync()
	compare("after the transfer in HIV", map[string]int{fc.ProgramHIV: 503})
}
