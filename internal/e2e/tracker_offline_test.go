package e2e

import (
	"strings"
	"testing"

	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// Tracker offline through the hub's own API (review O-02, O-18 to O-20, O-37).

const trackedEntities = "/api/tracker/trackedEntities"

// Offline, a clerk is not told of a program she may not read by the owners of a person,
// after a pull alone or after a colleague's online read, and the owner of the program
// she asks for is there (O-02).
func TestOwnersOfHiddenProgram(t *testing.T) {
	for _, c := range []struct{ name, without, reads string }{
		{"after a pull alone", fc.Program, fc.ProgramHIV},
		{"after a colleague's online read", fc.ProgramHIV, fc.Program},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			stages := map[string]bool{fc.Stage1: true, fc.Stage2: true, fc.StageHIV: true}
			e.central.Users["clerk_x"] = &fc.User{UID: "HubUsrClrkX", Username: "clerk_x", OrgUnits: []string{fc.Facility},
				ProgramRead: true, ProgramWrite: true, NoProgram: map[string]bool{c.without: true}, StageRead: stages, StageWrite: stages}
			e.central.Enrol("SeedTe00001", "HivEn000001", fc.ProgramHIV, nil)
			e.setup()
			a, b := e.web("nurse_a"), e.web("clerk_x")
			a.login()
			b.login()
			e.sync()
			a.json("GET", trackedEntities+"/SeedTe00001?program="+c.without+"&fields=*", nil, 200)
			e.offline()
			const fields = "&fields=trackedEntity,programOwners[orgUnit,program],enrollments[program]"
			for _, p := range []string{
				trackedEntities + "?program=" + c.reads + "&orgUnits=" + fc.Facility + fields,
				trackedEntities + "/SeedTe00001?program=" + c.reads + fields,
				trackedEntities + "/SeedTe00001?" + fields[1:],
			} {
				st, body := b.do("GET", p, nil)
				if st != 200 || strings.Contains(string(body), c.without) {
					t.Errorf("%s: %d %s names program %s, which she may not read", p, st, body, c.without)
				}
				if !strings.Contains(string(body), `"programOwners":[{"orgUnit":"`+fc.Facility+`","program":"`+c.reads+`"}]`) {
					t.Errorf("%s: the owner in %s is missing: %s", p, c.reads, body)
				}
			}
		})
	}
}
