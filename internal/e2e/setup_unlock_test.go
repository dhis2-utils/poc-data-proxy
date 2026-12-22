package e2e

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/dhis2/facility-hub/internal/config"
	"github.com/dhis2/facility-hub/internal/core"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// setupPage submits the set-up form as username and returns the page.
func (e *env) setupPage(username string) string {
	e.t.Helper()
	resp, err := e.web("hub_admin").postForm("/hub/setup", url.Values{"step": {"login"}, "central_url": {e.cSrv.URL},
		"username": {username}, "password": {fc.Password}})
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// O-21: an account that manages users gets no key slot, so a hub it set up locked for
// good at the next restart. Set-up refuses it, and another account can set the hub up.
func TestSetupRefusesUserAdministrator(t *testing.T) {
	e := newEnv(t)
	e.central.Users["hub_admin"].Authorities = []string{"ALL"}
	if page := e.setupPage("hub_admin"); !strings.Contains(page, "manage users") {
		t.Errorf("the set-up page does not say why it refuses: %.400s", page)
	}
	if e.app.Hub.Mode() != core.ModeSetup {
		t.Fatalf("mode %s after a refused set-up", e.app.Hub.Mode())
	}
	if n := e.central.TokensOf("hub_admin"); n != 0 {
		t.Errorf("%d tokens of the refused account left on central", n)
	}
	e.central.Users["hub_admin"].Authorities = nil
	e.setup()
}

// O-21: the link fails just after activation, so the set-up user's login on the hub
// fails. Their key slot is already there: they unlock the hub after a restart. The
// name was typed with a blank after it, as phone keyboards leave one.
func TestSetupUserUnlocksWhenLoginAfterSetupFails(t *testing.T) {
	e := newEnv(t)
	var failing bool
	e.central.OnTokenCreate = func(string) { failing = true }
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pw, ok := r.BasicAuth(); ok { // a DHIS2 that drops blanks around a username
			r.SetBasicAuth(strings.TrimSpace(user), pw)
		}
		if failing && r.URL.Path == "/api/me" {
			http.Error(w, "boom", 500)
			return
		}
		e.central.ServeHTTP(w, r)
	})
	if page := e.setupPage("hub_admin "); !strings.Contains(page, "This hub now serves") {
		t.Fatalf("set-up failed: %.400s", page)
	}
	failing, e.central.OnTokenCreate = false, nil
	e.stop() // before any other staff member logs in
	e.start()
	e.web("hub_admin").login()
	if !e.app.Hub.Unlocked() {
		t.Error("nobody can unlock the hub")
	}
}

// O-21: a hub that is active without any key slot (set up by an earlier release, or a
// power cut) cannot be unlocked by anyone: it starts as a hub that is not set up.
func TestActiveHubWithoutKeySlotIsNotSetUp(t *testing.T) {
	e := newEnv(t)
	e.setup()
	id := e.app.Hub.HubID()
	if _, err := e.app.Hub.Store.Keys.Exec(`DELETE FROM key_slots`); err != nil {
		t.Fatal(err)
	}
	e.stop()
	e.cfgHook = func(c *config.Config) { c.CentralURL = "" }
	e.start()
	if m := e.app.Hub.Mode(); m != core.ModeSetup {
		t.Fatalf("mode %s", m)
	}
	if e.app.Hub.HubID() != id {
		t.Error("the hub took another ID")
	}
	if _, err := os.Stat(e.app.Hub.SetupCodePath()); err != nil {
		t.Errorf("no setup code for a hub whose set-up needs one: %v", err)
	}
	e.cfgHook = nil // the address is set again, so set-up needs no code
	e.stop()
	e.start()
	e.setup()
	e.web("nurse_a").login()
}

// O-21: an upgrade hands the data key to the new process, so a hub without any key slot
// is open and working after it. It stays active, and the next staff member to log in
// gets the slot that unlocks it from then on.
func TestUpgradeKeepsOpenHubWithoutKeySlot(t *testing.T) {
	e := newEnv(t)
	e.setup()
	if _, err := e.app.Hub.Store.Keys.Exec(`DELETE FROM key_slots`); err != nil {
		t.Fatal(err)
	}
	dk, err := e.app.Hub.Store.DK()
	if err != nil {
		t.Fatal(err)
	}
	dk = bytes.Clone(dk)
	e.stop()
	e.startWith(dk)
	if !e.app.Hub.Unlocked() || e.app.Hub.Mode() != core.ModeActive {
		t.Fatalf("after the upgrade: mode %s, unlocked %v", e.app.Hub.Mode(), e.app.Hub.Unlocked())
	}
	e.web("nurse_a").login()
	e.stop()
	e.start()
	if m := e.app.Hub.Mode(); m != core.ModeActive {
		t.Fatalf("mode %s after a restart", m)
	}
	e.web("nurse_a").login()
	if !e.app.Hub.Unlocked() {
		t.Error("the staff member's key slot does not unlock the hub")
	}
}

// O-21: the power goes between the set-up user's key slot and the switch to active. A
// slot of a set-up that never finished opens nothing a new one needs.
func TestSetupAfterCutBetweenSlotAndActivation(t *testing.T) {
	e := newEnv(t)
	e.setup()
	if err := e.app.Hub.Store.SetMeta(core.MetaMode, core.ModeSetup); err != nil {
		t.Fatal(err)
	}
	e.stop()
	e.start()
	e.setup()
	e.stop()
	e.start()
	e.web("hub_admin").login()
	if !e.app.Hub.Unlocked() {
		t.Error("the second set-up's key does not unlock the hub")
	}
}

// O-36: a set-up whose settings cannot be written says so and undoes its registration,
// instead of reporting a hub that is not active.
func TestSetupReportsSettingsNotWritten(t *testing.T) {
	for _, key := range []string{core.MetaCentralURL, core.MetaPublicKey, core.MetaMode} {
		e := newEnv(t)
		keys := e.app.Hub.Store.Keys
		if _, err := keys.Exec(`CREATE TRIGGER full BEFORE INSERT ON meta WHEN NEW.key='` + key + `' BEGIN SELECT RAISE(ABORT, 'no space'); END`); err != nil {
			t.Fatal(err)
		}
		if page := e.setupPage("hub_admin"); !strings.Contains(page, "Setup failed") {
			t.Errorf("%s not written: the page does not say the set-up failed", key)
		}
		if n := e.central.TokensOf("hub_admin"); n != 0 {
			t.Errorf("%s not written: %d tokens left on central", key, n)
		}
		if _, err := keys.Exec(`DROP TRIGGER full`); err != nil {
			t.Fatal(err)
		}
		e.setup()
	}
}
