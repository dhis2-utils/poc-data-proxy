package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dhis2/facility-hub/internal/auth"
	fc "github.com/dhis2/facility-hub/internal/fakecentral"
)

// createStaff gives central a new user assigned to the facility, with a password of
// their own.
func (e *env) createStaff(uid, username, password string) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"id": uid, "username": username, "password": password,
		"organisationUnits": []any{map[string]any{"id": fc.Facility}}})
	req, _ := http.NewRequest("POST", e.cSrv.URL+"/api/users", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("hub_admin", fc.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		e.t.Fatalf("creating %s: %d", username, resp.StatusCode)
	}
}

// O-01: a login that names a colleague in a second key, "Username". DHIS2 reads the
// first, the hub read the second: the attacker took the colleague's account over.
func TestLoginNamingAColleagueInASecondKey(t *testing.T) {
	const attacker, attackerPw = "mallory", "Mallory-Pw-2026!"
	for _, body := range []string{
		`{"username":"` + attacker + `","password":"` + attackerPw + `","Username":"nurse_a"}`,
		`{"Username":"nurse_a","username":"` + attacker + `","password":"` + attackerPw + `"}`,
		`{"username":"nurse_a","password":"` + fc.Password + `x","Password":"` + attackerPw + `"}`,
	} {
		e := newEnv(t)
		e.createStaff("MalUsr00001", attacker, attackerPw)
		e.setup()
		e.web("nurse_a").login() // the colleague has used this hub
		before, _ := e.app.Hub.Store.UserByName("nurse_a")

		m := e.web(attacker)
		m.do("POST", "/api/auth/login", json.RawMessage(body))
		if st, b := m.do("GET", "/api/me?fields=id,username", nil); st == 200 && strings.Contains(string(b), "nurse_a") {
			t.Errorf("%s\nthe attacker's session is the colleague's: %s", body, b)
		}
		after, _ := e.app.Hub.Store.UserByName("nurse_a")
		if after.UserUID != before.UserUID || !bytes.Equal(after.WrappedDK, before.WrappedDK) {
			t.Errorf("%s\nthe colleague's key slot was replaced (user %s, was %s)", body, after.UserUID, before.UserUID)
		}
		e.offline()
		if st, b := e.web("nurse_a").do("POST", "/api/auth/login", map[string]string{"username": "nurse_a", "password": attackerPw}); st == 200 {
			t.Errorf("%s\noffline, the attacker's password opens the colleague's account: %s", body, b)
		}
		e.web("nurse_a").login() // with their own password
	}
}

// O-01: central says another user logged in than the one named: nobody is logged in,
// and nobody is registered.
func TestLoginRefusedWhenCentralNamesAnotherUser(t *testing.T) {
	e := newEnv(t)
	e.setup()
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/me" {
			rec := httptest.NewRecorder()
			e.central.ServeHTTP(rec, r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			io.WriteString(w, strings.ReplaceAll(rec.Body.String(), `"username":"nurse_a"`, `"username":"Nurse_A"`))
			return
		}
		e.central.ServeHTTP(w, r)
	})
	if st, b := e.web("nurse_a").do("POST", "/api/auth/login", map[string]string{"username": "nurse_a", "password": fc.Password}); st != 401 {
		t.Errorf("web login: %d %s", st, b)
	}
	if st, b := e.android("nurse_a").do("GET", "/api/system/info", nil); st != 401 {
		t.Errorf("Android's login: %d %s", st, b)
	}
	if u, _ := e.app.Hub.Store.UserByName("nurse_a"); u != nil {
		t.Error("the user was registered on the hub")
	}
}

// R-40, closed with O-01: a username central gave to a new account does not pass on
// what the hub held for the old one, whatever fails at the new account's login.
func TestUsernameReusedOnCentralDropsOldAccount(t *testing.T) {
	e := newEnv(t)
	e.setup()
	old := e.web("nurse_a")
	old.login()
	u, _ := e.app.Hub.Store.UserByName("nurse_a")
	if !u.HasPAT {
		t.Fatal("no token stored at the first login")
	}
	if c, _ := e.app.Hub.Store.GetCache(u.ID, "GET", auth.MeCacheKey); c == nil {
		t.Fatal("no profile stored at the first login")
	}
	e.central.Users["nurse_a"].UID = "NewNurse001"
	e.central.Users["nurse_a"].NoPAT = true
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/programs" || r.URL.Path == "/api/me" && r.URL.RawQuery == "" {
			http.Error(w, "boom", 500) // the access list and the profile
			return
		}
		e.central.ServeHTTP(w, r)
	})
	e.web("nurse_a").login()
	u, _ = e.app.Hub.Store.UserByName("nurse_a")
	if u.UserUID != "NewNurse001" {
		t.Fatalf("the hub knows the user as %s", u.UserUID)
	}
	if u.HasPAT {
		t.Error("the old account's token is still stored")
	}
	if c, _ := e.app.Hub.Store.GetCache(u.ID, "GET", auth.MeCacheKey); c != nil {
		t.Error("the old account's profile is still stored")
	}
	if e.app.Hub.Access(u.ID) != nil {
		t.Error("the old account's access list is still in use")
	}
	if st, _ := old.do("GET", "/hub/ui", nil); st == 200 {
		t.Error("the old account's session goes on")
	}
}

// The same when the access list is read but the aggregate one is not: such a failure
// is only logged, and the hub goes on with what it has stored.
func TestUsernameReusedDropsAggregateAccess(t *testing.T) {
	e := newEnv(t)
	e.setup()
	e.web("nurse_a").login()
	u, _ := e.app.Hub.Store.UserByName("nurse_a")
	if e.app.Hub.AggAccess(u.ID) == nil {
		t.Fatal("no aggregate access stored at the first login")
	}
	e.central.Users["nurse_a"].UID = "NewNurse001"
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dataEntry/metadata") {
			http.Error(w, "boom", 500)
			return
		}
		e.central.ServeHTTP(w, r)
	})
	e.web("nurse_a").login()
	if l := e.app.Hub.Access(u.ID); l == nil || l.UserUID != "NewNurse001" {
		t.Fatalf("the new account's access list was not stored: %+v", l)
	}
	if e.app.Hub.AggAccess(u.ID) != nil {
		t.Error("the new account has the old one's aggregate access")
	}
	e.stop() // nothing of it left in the store either
	e.start()
	e.offline()
	e.web("nurse_a").login()
	if e.app.Hub.AggAccess(u.ID) != nil {
		t.Error("the new account has the old one's aggregate access after a restart")
	}
}

// cutAnswer makes central's connection break half-way through its answer to requests
// that match, while on.
func (e *env) cutAnswer(on *atomic.Bool, match func(*http.Request) bool) {
	e.cSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !on.Load() || !match(r) {
			e.central.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		e.central.ServeHTTP(rec, r)
		b := rec.Body.Bytes()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.WriteHeader(rec.Code)
		w.Write(b[:len(b)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
}

// O-10: the link drops in the middle of the /api/me the hub keeps for offline use:
// the whole copy from the login before stays.
func TestCutProfileKeepsGoodCopy(t *testing.T) {
	e := newEnv(t)
	var cut atomic.Bool
	e.cutAnswer(&cut, func(r *http.Request) bool { return r.URL.Path == "/api/me" && r.URL.RawQuery == "" })
	e.setup()
	e.web("nurse_a").login()
	cut.Store(true)
	e.web("nurse_a").login()
	e.offline()
	c := e.web("nurse_a")
	c.login()
	if st, b := c.do("GET", "/api/me?fields=username", nil); st != 200 || !json.Valid(b) {
		t.Errorf("offline, after a login whose /api/me was cut: %d %q", st, b)
	}
}

// O-10: central's answer to the login itself is cut: no verdict on the password, so the
// login goes on offline, as when central does not answer at all.
func TestCutLoginAnswerLogsInOffline(t *testing.T) {
	e := newEnv(t)
	var cut atomic.Bool
	e.cutAnswer(&cut, func(r *http.Request) bool {
		return r.URL.Path == "/api/auth/login" || r.URL.Path == "/api/me" && r.URL.RawQuery == "fields=id"
	})
	e.setup()
	e.web("nurse_a").login()
	cut.Store(true)
	e.web("nurse_a").login()
	e.online() // the cut counted as central not answering
	if st, b := e.android("nurse_a").do("GET", "/api/me?fields=username", nil); st != 200 || !json.Valid(b) {
		t.Errorf("Android's login, cut: %d %q", st, b)
	}
}

// O-10: central refuses a disabled account, and the body of its 401 is cut. The status
// is the verdict: no offline login, and Android's cached login ends as for a whole 401.
func TestCutRefusalStaysARefusal(t *testing.T) {
	e := newEnv(t)
	var cut atomic.Bool
	e.cutAnswer(&cut, func(r *http.Request) bool {
		return r.URL.Path == "/api/auth/login" || r.URL.Path == "/api/me"
	})
	e.setup()
	e.web("nurse_a").login()
	android := e.android("nurse_a")
	if st, b := android.do("GET", "/api/me?fields=username", nil); st != 200 {
		t.Fatalf("Android before: %d %s", st, b)
	}
	e.central.Users["nurse_a"].Disabled = true
	cut.Store(true)
	if st, b := e.web("nurse_a").do("POST", "/api/auth/login", map[string]string{"username": "nurse_a", "password": fc.Password}); st != 401 {
		t.Errorf("web login: %d %s", st, b)
	}
	if !e.app.Hub.Online() {
		t.Error("a refusal from central put the hub offline")
	}
	if st, b := android.do("GET", "/api/me?fields=username", nil); st != 401 {
		t.Errorf("Android: %d %s", st, b)
	}
	if u, _ := e.app.Hub.Store.UserByName("nurse_a"); !u.NeedsLogin {
		t.Error("the refused user can still log in offline")
	}
}
