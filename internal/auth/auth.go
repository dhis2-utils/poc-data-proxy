// Package auth implements hub login (spec 7): online login is forwarded to central and
// registers the user on the hub (key slot, PAT, access list); offline login opens the
// user's key slot, which both checks the password and unlocks the store.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dhis2/facility-hub/internal/central"
	"github.com/dhis2/facility-hub/internal/compat"
	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/devkey"
	"github.com/dhis2/facility-hub/internal/hubcrypto"
	"github.com/dhis2/facility-hub/internal/store"
)

type Auth struct {
	H   *core.Hub
	thr throttle

	// AfterWebLogin runs after a browser's online login of a hub user (the proxy's
	// replay of the apps' requests). Android Capture keeps its own metadata.
	AfterWebLogin func(*core.Session)
}

// Failure is a login answer to send back verbatim.
type Failure struct {
	Status int
	Body   any
	Raw    []byte // central's body, when forwarding
	Header http.Header
}

func (a *Auth) api() compat.API {
	if api := a.H.API(); api != nil {
		return api
	}
	return compat.For("2.42")
}

const needsOnlineAgain = "needs connection: central refused this account; log in again online"

// LoginRequest is the body of POST /api/auth/login.
type LoginRequest struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	TwoFactor string `json:"twoFactorCode,omitempty"`
}

// LoginWeb handles the login app's JSON login from src (the client address). It
// returns the session and central's (or the hub's) answer body for the client.
func (a *Auth) LoginWeb(ctx context.Context, src string, req LoginRequest) (*core.Session, any, *Failure) {
	if f := a.Begin(src, req.Username); f != nil {
		return nil, nil, f
	}
	sess, body, f := a.loginWeb(ctx, req)
	a.end(src, req.Username, f)
	return sess, body, f
}

// Begin reserves a login attempt for src as user, or refuses it while src is locked
// out for user. Each attempt it lets through must be closed with End.
func (a *Auth) Begin(src, user string) *Failure {
	d := a.thr.begin(src, user)
	if d <= 0 {
		return nil
	}
	return &Failure{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {strconv.Itoa(int(d.Seconds()) + 1)}},
		Body: a.api().WebMessage(http.StatusTooManyRequests, "too many failed logins; try again later", "")}
}

// End closes an attempt Begin let through, for logins the hub checks elsewhere (the
// setup page): failed counts it, otherwise it clears this user's counter from src.
func (a *Auth) End(src, user string, failed bool) { a.thr.end(src, user, failed, !failed) }

// end closes a login attempt: 401 counts as a wrong password, success clears, other
// failures (central unreachable, 5xx) give no verdict on the password.
func (a *Auth) end(src, user string, f *Failure) {
	a.thr.end(src, user, f != nil && f.Status == http.StatusUnauthorized, f == nil)
}

// ask sends a request to central and reads the whole answer. One cut off half-way
// counts as central not answering, so that it is never taken for a whole one (review
// O-10). Any status but 200 is central's verdict whatever follows: with a refusal
// dropped for its cut body, a disabled user was logged in offline.
func (a *Auth) ask(ctx context.Context, method, path string, body []byte, with central.Auth) (*http.Response, []byte, error) {
	resp, err := a.H.Central.Do(ctx, method, path, body, with, nil)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil && resp.StatusCode == http.StatusOK {
		a.H.Central.Failed(ctx, err)
		return nil, nil, fmt.Errorf("%w: %v", central.ErrNetwork, err)
	}
	return resp, b, nil
}

func (a *Auth) loginWeb(ctx context.Context, req LoginRequest) (*core.Session, any, *Failure) {
	if a.H.Online() {
		// The body is made from what the hub read, never the client's own: Go matches
		// field names whatever their case and DHIS2 does not, so a body with "username"
		// and "Username" named one user to central and another to the hub, and a staff
		// member took over a colleague's account with their own password (review O-01).
		body, _ := json.Marshal(req)
		resp, b, err := a.ask(ctx, "POST", "/api/auth/login", body, central.Auth{})
		if err == nil {
			var body struct {
				LoginStatus string `json:"loginStatus"`
				RedirectURL string `json:"redirectUrl"`
			}
			json.Unmarshal(b, &body)
			if resp.StatusCode != http.StatusOK || body.LoginStatus != "SUCCESS" {
				if resp.StatusCode == http.StatusUnauthorized {
					// Central refused the password (changed, or the account disabled):
					// the user's cached Basic credentials are no longer fresh, so
					// Android's next request is checked with central at once instead
					// of passing on the cache for up to BasicRecheck (B3). They stay
					// cached, so during a lockout the staff member's own device still
					// passes from the address it was verified from (L2).
					a.H.Sessions.Unverify(req.Username)
				}
				return nil, nil, &Failure{Status: resp.StatusCode, Raw: b}
			}
			cookie := centralCookie(resp)
			sess, f := a.registerOnline(ctx, req.Username, req.Password, central.Auth{Cookie: cookie})
			if f != nil {
				return nil, nil, f
			}
			if a.AfterWebLogin != nil {
				a.AfterWebLogin(sess)
			}
			return sess, a.api().LoginSuccess(a.relative(body.RedirectURL)), nil
		}
		if !central.IsNetwork(err) {
			return nil, nil, &Failure{Status: 502, Body: a.api().WebMessage(502, err.Error(), "")}
		}
	}
	sess, f := a.loginOffline(ctx, req.Username, req.Password)
	if f != nil {
		return nil, nil, f
	}
	return sess, a.api().LoginSuccess("/"), nil
}

// LoginBasic handles HTTP Basic auth (Android and API clients) from src. It runs the
// online or offline login the first time a credential is seen (spec 7.1). During a
// lockout a cached credential passes only from the address it was verified from, so
// the staff member's tablet goes on working, while from elsewhere the right password
// gets 429 as a wrong one does (L2).
func (a *Auth) LoginBasic(ctx context.Context, src, username, password string) (*core.Session, *Failure) {
	if cached, _ := a.H.Sessions.Basic(username, password); cached == nil || cached.BasicFrom != src {
		if f := a.Begin(src, username); f != nil {
			return nil, f
		}
	} else {
		// Not throttled, but counted as before; end releases a reservation, so make one.
		a.thr.reserve(src, username)
	}
	sess, f := a.loginBasic(ctx, src, username, password)
	a.end(src, username, f)
	return sess, f
}

func (a *Auth) loginBasic(ctx context.Context, src, username, password string) (*core.Session, *Failure) {
	cached, fresh := a.H.Sessions.Basic(username, password)
	if cached != nil && (fresh || !a.H.Online()) {
		return cached, nil
	}
	if a.H.Online() {
		auth := central.Auth{Username: username, Password: password}
		resp, b, err := a.ask(ctx, "GET", "/api/me?fields=id", nil, auth)
		if err == nil {
			if resp.StatusCode != http.StatusOK {
				if resp.StatusCode == http.StatusUnauthorized && a.wasGood(cached, username, password) {
					// Central refused a password that worked before: the account was
					// disabled or the password changed. End the user's hub sessions,
					// and keep them from logging in offline until an online login
					// succeeds again. Any other refused password is just a wrong one:
					// usernames are not secret, so it must not log the user out
					// (review R-05).
					a.H.Sessions.DropUser(username)
					if u, _ := a.H.Store.UserByName(username); u != nil {
						a.H.Store.SetNeedsLogin(u.ID, true)
					}
				}
				return nil, &Failure{Status: resp.StatusCode, Raw: b, Header: http.Header{"Content-Type": resp.Header["Content-Type"]}}
			}
			if cached != nil {
				a.H.Sessions.Verified(cached)
				return cached, nil
			}
			sess, f := a.registerOnline(ctx, username, password, auth)
			if f != nil {
				return nil, f
			}
			if sess.UserID != 0 || a.H.Unlocked() {
				// A pass-through session made while the store is locked is not cached:
				// the device would keep it for up to 12 hours, and the user would never
				// be registered once the store unlocks (I9c).
				a.H.Sessions.SetBasic(username, password, src, sess)
			}
			return sess, nil
		}
		if !central.IsNetwork(err) {
			return nil, &Failure{Status: 502, Body: a.api().WebMessage(502, err.Error(), "")}
		}
		if cached != nil {
			return cached, nil // central went away mid-check; the credential was good
		}
	}
	sess, f := a.loginOffline(ctx, username, password)
	if f == nil {
		a.H.Sessions.SetBasic(username, password, src, sess)
	}
	return sess, f
}

// wasGood reports whether central accepted this password for username before: it is
// cached as a verified Basic credential, or it opens the user's key slot (written at an
// online login).
func (a *Auth) wasGood(cached *core.Session, username, password string) bool {
	if cached != nil {
		return true
	}
	u, _ := a.H.Store.UserByName(username)
	if u == nil {
		return false
	}
	_, _, err := hubcrypto.UnwrapSlot(u.WrappedDK, password, u.KEKSalt, devkey.Key())
	return err == nil
}

// registerOnline runs steps 2-5 of online login after central accepted the password.
// Failures here never fail the login: the user can still work through the hub online.
// Only central naming another user than the one who logged in does.
func (a *Auth) registerOnline(ctx context.Context, username, password string, with central.Auth) (*core.Session, *Failure) {
	h := a.H
	me, err := h.FetchMe(ctx, with)
	if err != nil {
		slog.Warn("login: /api/me failed", "user", username, "err", err)
		return h.Sessions.New(0, username, with), nil
	}
	if !sameUser(username, me.Username) {
		slog.Error("login refused: central says another user logged in", "user", username, "central", me.Username)
		return nil, &Failure{Status: http.StatusUnauthorized, Body: a.api().WebMessage(http.StatusUnauthorized,
			"central logged in another user than the one named", "")}
	}
	if path := h.FacilityPath(); path != "" && !me.Belongs(path) {
		// Only facility staff get a key slot and a stored token. Anyone
		// else is passed through to central, as when the store is locked (REVIEW-2 F5).
		slog.Info("login: user is not facility staff; pass-through only", "user", username)
		return h.Sessions.New(0, username, with), nil
	}
	if me.ManagesUsers() {
		// Nor do accounts that can manage users on central: one password and the disk
		// or the stick would give their token, and with it any account (review R-25).
		// Without a token their offline saves could never be sent, so no slot either.
		slog.Info("login: user can manage users on central; pass-through only", "user", username)
		if u, _ := h.Store.UserByName(username); u != nil {
			if !h.Unlocked() {
				// Theirs may be the last key that opens the hub (DropUserToken): with
				// it open, colleagues can log in and get their own.
				if dk, _, err := hubcrypto.UnwrapSlot(u.WrappedDK, password, u.KEKSalt, devkey.Key()); err == nil {
					if err := h.Unlock(dk); err != nil {
						slog.Warn("login: unlock", "user", username, "err", err)
					} else if fresh, _ := h.Store.UserByID(u.ID); fresh != nil {
						u = fresh // with their token, readable now
					}
				}
			}
			h.DropUserToken(ctx, u, with)
		}
		return h.Sessions.New(0, username, with), nil
	}
	known, _ := h.Store.UserByName(username)
	userID, err := a.EnsureKeySlot(ctx, username, me.ID, password)
	if err != nil {
		slog.Warn("login: user not registered on hub", "user", username, "err", err)
		return h.Sessions.New(0, username, with), nil
	}
	if known == nil {
		// Their first pull now: until it runs the hub has nothing of theirs offline,
		// and the next cycle can be 15 minutes away.
		defer h.TriggerSync()
	}
	u, _ := h.Store.UserByID(userID)
	if _, err := h.RefreshServerVersion(ctx, with); err != nil {
		slog.Warn("login: system info", "err", err)
	}
	if err := h.EnsurePAT(ctx, u, with, password); err != nil { // replaces a refused PAT (needs_login)
		slog.Warn("login: PAT", "user", username, "err", err)
	}
	h.Store.SetNeedsLogin(userID, false) // central just accepted the password
	h.AddUserPrograms(ctx, with)
	if err := h.RefreshAccessWith(ctx, userID, with); err != nil {
		slog.Warn("login: access refresh", "user", username, "err", err)
	}
	a.storeMe(ctx, userID)
	h.Store.TouchLogin(userID)
	slog.Info("online login", "user", username)
	return h.Sessions.New(userID, username, with), nil
}

// sameUser reports whether the username central gives is the one that was typed. DHIS2
// tells upper from lower case. 2.42.7.1 and 2.43.3 refuse blanks around a username;
// later source drops them unless a user has exactly that name (UserService.
// resolveTypedUsername), and then central's name is the trimmed one.
func sameUser(typed, central string) bool {
	return central != "" && (central == typed || central == strings.TrimSpace(typed))
}

// MeCacheKey is where the user's full /api/me is kept; offline, /api/me with any
// fields selection is answered from it (Capture asks for many variants).
const MeCacheKey = "hub:/api/me"

func (a *Auth) storeMe(ctx context.Context, userID int64) {
	auth, err := a.H.UpstreamAuth(userID)
	if err != nil {
		return
	}
	resp, b, err := a.ask(ctx, "GET", "/api/me", nil, auth)
	if err != nil {
		return // the copy from an earlier login stays
	}
	if resp.StatusCode == http.StatusOK {
		a.H.Store.PutCache(userID, "GET", MeCacheKey, &store.CachedResponse{Status: 200,
			Header: http.Header{"Content-Type": {"application/json;charset=UTF-8"}}, Body: b})
	}
}

var errLockedNewUser = errors.New("store is locked and this user has no key slot; a known user must log in first")

// EnsureKeySlot makes sure the user has a key slot that opens with this password,
// unlocking the store if needed (spec 7.1 steps 3-4, spec 9.1). The slot is the only
// password verifier the hub keeps.
func (a *Auth) EnsureKeySlot(ctx context.Context, username, userUID, password string) (int64, error) {
	h := a.H
	u, err := h.Store.UserByName(username)
	if err != nil {
		return 0, err
	}
	if !h.Unlocked() {
		if u == nil {
			return 0, errLockedNewUser
		}
		dk, bound, err := hubcrypto.UnwrapSlot(u.WrappedDK, password, u.KEKSalt, devkey.Key())
		if err != nil {
			// Password changed on central while the store was locked; the old slot
			// cannot be opened with the new password.
			return 0, errors.New("key slot does not open with the current password; another known user must log in first")
		}
		if err := h.Unlock(dk); err != nil {
			return 0, err
		}
		if u, err = h.Store.UserByID(u.ID); err != nil {
			return 0, err
		}
		if u.UserUID != userUID || (!bound && devkey.Key() != nil) {
			return a.writeSlot(ctx, username, userUID, password) // and bind it to the device
		}
		return u.ID, nil
	}
	if u != nil && u.UserUID == userUID && slotOpens(u, password) {
		return u.ID, nil
	}
	// New user, or password changed (detected at online login): replace the slot.
	return a.writeSlot(ctx, username, userUID, password)
}

// slotOpens reports whether the user's slot opens with password, bound to the device
// key where the hub has one (otherwise it is written again, bound).
func slotOpens(u *store.User, password string) bool {
	_, bound, err := hubcrypto.UnwrapSlot(u.WrappedDK, password, u.KEKSalt, devkey.Key())
	return err == nil && (bound || devkey.Key() == nil)
}

func (a *Auth) writeSlot(ctx context.Context, username, userUID, password string) (int64, error) {
	dk, err := a.H.Store.DK()
	if err != nil {
		return 0, err
	}
	u, err := a.H.Store.UserByName(username)
	if err != nil {
		return 0, err
	}
	if u != nil && u.UserUID != "" && u.UserUID != userUID {
		if err := a.H.ForgetAccount(ctx, u); err != nil {
			return 0, err
		}
	}
	salt, err := hubcrypto.RandomBytes(16)
	if err != nil {
		return 0, err
	}
	slot, stick, err := hubcrypto.WrapSlot(dk, password, salt, devkey.Key())
	if err != nil {
		return 0, err
	}
	id, err := a.H.Store.UpsertCredentials(username, userUID, salt, slot)
	if err != nil {
		return 0, err
	}
	return id, a.H.Store.SetStickSlot(id, stick)
}

func (a *Auth) loginOffline(ctx context.Context, username, password string) (*core.Session, *Failure) {
	h := a.H
	u, err := h.Store.UserByName(username)
	if err != nil || u == nil {
		// The same answer, after the same work, as a wrong password: offline the hub
		// must not tell which usernames it knows (review M3).
		hubcrypto.DeriveKEK(password, dummySalt)
		st, body := a.api().LoginFailure()
		return nil, &Failure{Status: st, Body: body}
	}
	dk, bound, err := hubcrypto.UnwrapSlot(u.WrappedDK, password, u.KEKSalt, devkey.Key())
	if err != nil {
		st, body := a.api().LoginFailure()
		return nil, &Failure{Status: st, Body: body}
	}
	if u.NeedsLogin {
		// Central refused this user's token or password since the last online login
		// (spec 8.3 cannot see revoked access offline; this it can see).
		return nil, &Failure{Status: 401, Body: a.api().WebMessage(401, needsOnlineAgain, "")}
	}
	if !h.Unlocked() {
		if err := h.Unlock(dk); err != nil {
			return nil, &Failure{Status: 500, Body: a.api().WebMessage(500, "unlock failed", "")}
		}
	}
	if !bound && devkey.Key() != nil {
		if u, err := h.Store.UserByID(u.ID); err == nil {
			a.writeSlot(ctx, username, u.UserUID, password) // bind it to the device
		}
	}
	h.Store.TouchLogin(u.ID)
	slog.Info("offline login", "user", username)
	return h.Sessions.New(u.ID, username, central.Auth{}), nil
}

// centralCookie returns "NAME=value" of central's session cookie. The name is set
// per instance (JSESSIONID, JSESSIONID_<name>, ...), so match the prefix.
func centralCookie(resp *http.Response) string {
	var parts []string
	for _, c := range resp.Cookies() {
		if strings.HasPrefix(c.Name, "JSESSIONID") || strings.HasPrefix(c.Name, "SESSION") {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	return strings.Join(parts, "; ")
}

func (a *Auth) relative(u string) string {
	if u = a.H.Central.Local(u); u == "" {
		return "/"
	}
	return u
}

// --- request identification ---------------------------------------------------------

// Identify returns the request's session: hub cookie or HTTP Basic. A Basic credential
// that fails login yields a Failure to send back.
func (a *Auth) Identify(r *http.Request) (*core.Session, *Failure) {
	if s := a.H.Sessions.FromCookie(r); s != nil {
		if !a.MustLogInAgain(s) {
			return s, nil
		}
		return nil, &Failure{Status: 401, Body: a.api().WebMessage(401, needsOnlineAgain, "")}
	}
	if user, pw, ok := r.BasicAuth(); ok {
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		s, f := a.LoginBasic(ctx, Source(r), user, pw)
		if s != nil && a.MustLogInAgain(s) {
			// Online, a fresh Basic login may clear the flag; offline it refuses.
			s, f = a.LoginBasic(ctx, Source(r), user, pw)
			if s != nil && a.MustLogInAgain(s) {
				return nil, &Failure{Status: 401, Body: a.api().WebMessage(401, needsOnlineAgain, "")}
			}
		}
		return s, f
	}
	return nil, nil
}

// MustLogInAgain ends a session whose user central has refused since it began (a
// push or access refresh got 401). Without this a disabled user kept reading and
// writing through the hub until it restarted (review M4).
func (a *Auth) MustLogInAgain(s *core.Session) bool {
	if s.UserID == 0 {
		return false
	}
	u, err := a.H.Store.UserByID(s.UserID)
	if err != nil || u == nil || !u.NeedsLogin {
		return false
	}
	a.H.Sessions.DropUser(s.Username)
	return true
}

// WriteFailure sends a login failure.
func WriteFailure(w http.ResponseWriter, f *Failure) {
	for k, v := range f.Header {
		w.Header()[k] = v
	}
	if f.Raw != nil {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
		}
		w.WriteHeader(f.Status)
		w.Write(f.Raw)
		return
	}
	core.WriteJSON(w, f.Status, f.Body)
}

// --- handlers --------------------------------------------------------------------------

// HandleLogin serves POST /api/auth/login.
func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		a.H.WebError(w, 405, "Method not allowed", "")
		return
	}
	raw, _ := core.ReadBody(r, 1<<16)
	var req LoginRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.Username == "" {
		a.H.WebError(w, 400, "Invalid login request", "")
		return
	}
	sess, body, f := a.LoginWeb(r.Context(), Source(r), req)
	if f != nil {
		WriteFailure(w, f)
		return
	}
	core.SetSessionCookie(w, sess, a.H.Cfg.TLS, a.H.Sessions.Max)
	core.WriteJSON(w, 200, body)
}

// HandleLogout serves the 2.42 header bar's logout (GET .../logout.action -> 302 /).
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if s := a.H.Sessions.FromCookie(r); s != nil {
		a.H.Sessions.Delete(s.Token)
		a.H.Sessions.DropBasic(s.Username)
		if s.Upstream.Cookie != "" && a.H.Online() {
			// End the central session the login created too.
			if resp, err := a.H.Central.Do(r.Context(), "GET", "/dhis-web-commons-security/logout.action", nil, s.Upstream, nil); err == nil {
				resp.Body.Close()
			}
		}
	}
	core.ClearSessionCookie(w, a.H.Cfg.TLS)
	http.Redirect(w, r, "/", http.StatusFound)
}

// dummySalt is used to spend the cost of a key slot check on unknown usernames.
var dummySalt = []byte("facility-hub-no-such-user")
