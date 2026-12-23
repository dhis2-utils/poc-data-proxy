package live

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"testing"

	tk "github.com/dhis2/facility-hub/internal/testkit"
)

// O-01, against DHIS2 itself: a staff member logs in with their own password and names
// a colleague in a second key, "Username". DHIS2 reads the first key only, so the hub
// must too: it took the login as the colleague's.
func TestLoginCannotTakeOverColleague(t *testing.T) {
	e := tk.Start(t)
	if !e.Live() {
		t.Skip("needs DHIS2: internal/e2e covers the fake central (TestLoginNamingAColleagueInASecondKey)")
	}
	e.Setup()
	const attackerPw, victimPw = "Attacker-Pw-1!", "Victim-Pw-1!"
	attacker, victim := e.NewUserLike("clerk"), e.NewUserLike("nurse")
	e.SetUserPassword(attacker, attackerPw)
	e.SetUserPassword(victim, victimPw)
	client := func(u tk.User, pw string) *tk.Client {
		c := e.Web("nurse")
		jar, _ := cookiejar.New(nil)
		c.HTTP = &http.Client{Jar: jar}
		c.User, c.Password = u.Username, pw
		return c
	}
	login := func(user, pw string) int {
		st, _ := client(victim, pw).Do("POST", "/api/auth/login", map[string]string{"username": user, "password": pw})
		return st
	}
	client(victim, victimPw).Login() // the colleague has used this hub

	m := client(attacker, attackerPw)
	body, _ := json.Marshal(map[string]string{"username": attacker.Username, "password": attackerPw, "Username": victim.Username})
	m.Do("POST", "/api/auth/login", json.RawMessage(body))
	st, b := m.Do("GET", "/api/me?fields=username", nil)
	var me struct{ Username string }
	json.Unmarshal(b, &me)
	if st == 200 && me.Username == victim.Username {
		t.Errorf("%s's session is %s's", attacker.Username, victim.Username)
	}
	// A blank after the username: the hub gives DHIS2's own answer (401 on 2.42.7.1 and 2.43.3).
	want, _, err := e.Central.As(victim.Username+" ", victimPw).Do("GET", "/api/me", nil)
	if err != nil {
		t.Fatal(err)
	}
	if st := login(victim.Username+" ", victimPw); st != want {
		t.Errorf("a login with a blank after the username: %d, central %d", st, want)
	}
	e.Offline()
	defer e.Online()
	if st := login(victim.Username, victimPw); st != 200 {
		t.Errorf("offline, the colleague's own password: %d", st)
	}
	if st := login(victim.Username, attackerPw); st == 200 {
		t.Error("offline, the attacker's password opens the colleague's account")
	}
}
