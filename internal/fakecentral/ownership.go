package fakecentral

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/dhis2/facility-hub/internal/tracker"
)

// Ownership, as central keeps it: per tracked entity and program.

// owner returns who owns te in program: set by a transfer, else where it was
// registered. Without a program, the owner in Program (the tests' first program).
// Call with c.mu held.
func (c *Central) owner(te, program string) string {
	if ou, ok := c.owners[te+"|"+cmp.Or(program, Program)]; ok {
		return ou
	}
	return tracker.Str(c.objects[te], "orgUnit")
}

// Transfer moves te's ownership in Program to ou (as an admin would on central).
func (c *Central) Transfer(te, ou string) {
	c.TransferIn(te, Program, ou)
}

// TransferIn moves te's ownership in program to ou; its other programs keep theirs.
func (c *Central) TransferIn(te, program, ou string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setOwner(te, program, ou)
}

// Move registers te at ou and makes ou its owner in every program, as when a person
// moves away.
func (c *Central) Move(te, ou string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o := c.objects[te]; o != nil {
		o["orgUnit"] = ou
	}
	for _, p := range []string{Program, ProgramHIV} {
		c.setOwner(te, p, ou)
	}
}

// setOwner moves ownership in program and, like DHIS2 2.42, bumps the tracked
// entity's updatedAt.
func (c *Central) setOwner(te, program, ou string) {
	c.owners[te+"|"+program] = ou
	if o := c.objects[te]; o != nil {
		o["updatedAt"] = c.now()
	}
}

func inScope(ous []string, ou string) bool {
	return slices.Contains(ous, ou) || slices.Contains(ous, "root")
}

// canRead applies ownership in program: the owner in the user's capture scope (or,
// for an open program, search scope), or unexpired temporary ownership. Call with
// c.mu held.
func (c *Central) canRead(u *User, te, program string) bool {
	owner := c.owner(te, program)
	if inScope(u.OrgUnits, owner) {
		return true
	}
	if until, ok := c.temp[u.Username+"|"+te+"|"+cmp.Or(program, Program)]; ok && time.Now().Before(until) {
		return true
	}
	if c.Protected {
		return false
	}
	search := u.SearchOrgUnits
	if search == nil {
		search = u.OrgUnits
	}
	return inScope(search, owner)
}

// getTE answers GET /api/tracker/trackedEntities/{uid}, refusing a protected
// enrollment like central (403 OWNERSHIP_ACCESS_DENIED).
func (c *Central) getTE(w http.ResponseWriter, r *http.Request, u *User, uid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.objects[uid]
	if o == nil || c.kinds[uid] != "trackedEntity" {
		webMessage(w, 404, "TrackedEntity with id "+uid+" could not be found.", "")
		return
	}
	program := r.URL.Query().Get("program")
	if program != "" && !c.canRead(u, uid, program) {
		webMessage(w, 403, "OWNERSHIP_ACCESS_DENIED", "")
		return
	}
	te := deepCopy(o)
	te["attributes"] = attributesFor(o, program, true)
	var enrs []any
	if isTrackerProgram(program) {
		for _, eu := range c.order {
			if e := c.objects[eu]; c.kinds[eu] == "enrollment" && e["trackedEntity"] == uid && e["program"] == program {
				en := deepCopy(e)
				en["attributes"] = attributesFor(o, program, false)
				var evs []any
				for _, vu := range c.order {
					if ev := c.objects[vu]; c.kinds[vu] == "event" && ev["enrollment"] == eu && canSeeEvent(u, ev) {
						evs = append(evs, deepCopy(ev))
					}
				}
				en["events"] = orEmpty(evs)
				enrs = append(enrs, en)
			}
		}
		te["programOwners"] = []any{tracker.M{"orgUnit": c.owner(uid, program), "trackedEntity": uid, "program": program}}
	}
	te["enrollments"] = orEmpty(enrs)
	te["relationships"] = []any{}
	writeJSON(w, 200, te)
}

// getEvent answers GET /api/tracker/events/{uid}: an event of a person the user may
// read (ownership, temporary ownership), else 404 as central.
func (c *Central) getEvent(w http.ResponseWriter, u *User, uid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ev := c.objects[uid]
	if ev == nil || c.kinds[uid] != "event" || !canSeeEvent(u, ev) {
		webMessage(w, 404, "Event with id "+uid+" could not be found.", "")
		return
	}
	if en := c.objects[fmt.Sprint(ev["enrollment"])]; en != nil && !c.canRead(u, fmt.Sprint(en["trackedEntity"]), tracker.Str(en, "program")) {
		webMessage(w, 404, "Event with id "+uid+" could not be found.", "")
		return
	}
	writeJSON(w, 200, deepCopy(ev))
}

// transfer answers PUT /api/tracker/ownership/transfer?trackedEntity=&program=&ou=
// (orgUnit= as 2.43 names it is accepted too).
func (c *Central) transfer(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	te := q.Get("trackedEntity")
	c.mu.Lock()
	defer c.mu.Unlock()
	program := q.Get("program")
	if c.objects[te] == nil || !isTrackerProgram(program) || !c.canRead(u, te, program) {
		webMessage(w, 403, "OWNERSHIP_ACCESS_DENIED", "")
		return
	}
	c.setOwner(te, program, cmp.Or(q.Get("orgUnit"), q.Get("ou")))
	writeJSON(w, 200, map[string]any{"httpStatus": "OK", "httpStatusCode": 200, "status": "OK", "message": "Ownership transferred"})
}

// override answers POST /api/tracker/ownership/override?trackedEntity=&program=&reason=.
func (c *Central) override(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	te := q.Get("trackedEntity")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.objects[te] == nil || !isTrackerProgram(q.Get("program")) || q.Get("reason") == "" {
		webMessage(w, 409, "Temporary ownership requires a tracked entity, the program and a reason", "")
		return
	}
	c.temp[u.Username+"|"+te+"|"+q.Get("program")] = time.Now().Add(c.TempAccess)
	writeJSON(w, 200, map[string]any{"httpStatus": "OK", "httpStatusCode": 200, "status": "OK",
		"message": "Temporary Ownership granted"})
}

// ExpireTemporaryAccess ends every temporary ownership now.
func (c *Central) ExpireTemporaryAccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.temp)
}
