package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Roles, weakest first. A viewer reads, an operator also controls miners, an
// admin also manages settings, miners and people.
var roles = []string{"viewer", "operator", "admin"}

const (
	sessionLife = 30 * 24 * time.Hour
	minPassword = 10
	maxFails    = 5
	lockFor     = 5 * time.Minute
)

var pbkdf2Iter = 600_000 // tests lower this

type User struct {
	Name       string    `json:"name"`
	Role       string    `json:"role"`
	Salt       string    `json:"salt"`
	Hash       string    `json:"hash"`
	Iter       int       `json:"iter"`
	MustChange bool      `json:"mustChange"` // an admin chose this password
	Created    time.Time `json:"created"`
	LastLogin  time.Time `json:"lastLogin"`
}

// Session is stored under the SHA-256 of its token, never the token itself.
type Session struct {
	User    string    `json:"user"`
	Expires time.Time `json:"expires"`
}

type fails struct {
	n     int
	until time.Time
}

var (
	userName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	hashSlot = make(chan struct{}, 2) // hashing is slow on purpose; don't let it eat the pod
)

func derive(pw, salt string, iter int) string {
	hashSlot <- struct{}{}
	defer func() { <-hashSlot }()
	k, err := pbkdf2.Key(sha256.New, pw, []byte(salt), iter, 32)
	if err != nil {
		panic(err) // only for invalid parameters
	}
	return hex.EncodeToString(k)
}

func (u *User) setPassword(pw string) error {
	if len(pw) < minPassword || len(pw) > 200 {
		return fmt.Errorf("use a password of at least %d characters", minPassword)
	}
	u.Salt, u.Iter = rand.Text(), pbkdf2Iter
	u.Hash = derive(pw, u.Salt, u.Iter)
	return nil
}

func (u User) check(pw string) bool {
	return subtle.ConstantTimeCompare([]byte(derive(pw, u.Salt, u.Iter)), []byte(u.Hash)) == 1
}

func tokenKey(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

// ensureAdmin creates the first account from ADMIN_PASSWORD, or resets it when
// ADMIN_RESET=1, which is the way back in for a locked-out owner.
func (a *App) ensureAdmin(pass string, reset bool) error {
	if pass == "" || len(a.st.Users) > 0 && !reset {
		return nil
	}
	u := &User{Name: "admin", Role: "admin", Created: time.Now()}
	if err := u.setPassword(pass); err != nil {
		return fmt.Errorf("ADMIN_PASSWORD: %w", err)
	}
	if old := a.st.Users["admin"]; old != nil {
		u.Created = old.Created
	}
	a.st.Users["admin"] = u
	a.dropSessions("admin", "")
	return nil
}

func (a *App) dropSessions(user, exceptKey string) {
	maps.DeleteFunc(a.st.Sessions, func(k string, s Session) bool { return s.User == user && k != exceptKey })
}

type ctxKey struct{}

type identity struct {
	Name, Role, key string
	MustChange      bool
}

func loopbackHost(h string) bool {
	if x, _, err := net.SplitHostPort(h); err == nil {
		h = x
	}
	return h == "localhost" || h == "127.0.0.1" || h == "[::1]" || h == "::1"
}

func who(r *http.Request) identity { id, _ := r.Context().Value(ctxKey{}).(identity); return id }

func (a *App) identify(r *http.Request) (identity, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.st.Users) == 0 { // local use only: main refuses this on a real address
		return identity{Name: "local", Role: "admin"}, loopbackHost(r.Host) // stops DNS rebinding
	}
	c, err := r.Cookie("mc_session")
	if err != nil {
		return identity{}, false
	}
	k := tokenKey(c.Value)
	s, ok := a.st.Sessions[k]
	if !ok || time.Now().After(s.Expires) {
		delete(a.st.Sessions, k)
		return identity{}, false
	}
	u := a.st.Users[s.User]
	if u == nil {
		return identity{}, false
	}
	return identity{u.Name, u.Role, k, u.MustChange}, true
}

// need lets a request through when the signed-in person has at least role.
func (a *App) need(role string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := a.identify(r)
		switch {
		case !ok:
			fail(w, 401, "sign in")
		case id.MustChange && role != "":
			fail(w, 403, "choose a new password first")
		case role != "" && slices.Index(roles, id.Role) < slices.Index(roles, role):
			fail(w, 403, "your account ("+id.Role+") can't do that")
		default:
			h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
		}
	}
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name, Password string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Password) > 200 {
		fail(w, 400, "bad request body")
		return
	}
	in.Name = strings.ToLower(strings.TrimSpace(in.Name))
	now := time.Now()
	a.mu.Lock()
	u, known := User{Salt: "x", Iter: pbkdf2Iter}, false // unknown names cost the same time
	if x := a.st.Users[in.Name]; x != nil {
		u, known = *x, true
	}
	f := a.fails[in.Name]
	if now.Before(f.until) {
		a.mu.Unlock()
		fail(w, 429, "Too many wrong passwords. Try again in a few minutes.")
		return
	}
	// Count the attempt before the slow check, so parallel guesses all count.
	f.n++
	if f.n >= maxFails {
		f = fails{0, now.Add(lockFor)}
	}
	if len(a.fails) > 1000 {
		clear(a.fails)
	}
	a.fails[in.Name] = f
	a.mu.Unlock()
	if !u.check(in.Password) || !known {
		fail(w, 401, "Wrong name or password.")
		return
	}
	tok := rand.Text() + rand.Text()
	a.mu.Lock()
	cur := a.st.Users[in.Name]
	if cur == nil || cur.Hash != u.Hash { // changed while we were hashing
		a.mu.Unlock()
		fail(w, 401, "Wrong name or password.")
		return
	}
	delete(a.fails, in.Name)
	cur.LastLogin = now
	maps.DeleteFunc(a.st.Sessions, func(_ string, s Session) bool { return now.After(s.Expires) })
	a.st.Sessions[tokenKey(tok)] = Session{in.Name, now.Add(sessionLife)}
	a.mu.Unlock()
	a.save()
	http.SetCookie(w, &http.Cookie{Name: "mc_session", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: !loopbackHost(r.Host), MaxAge: int(sessionLife.Seconds())})
	reply(w, map[string]string{"ok": "Signed in"})
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	id := who(r)
	a.mu.Lock()
	if r.URL.Query().Get("all") == "1" {
		a.dropSessions(id.Name, "")
	} else {
		delete(a.st.Sessions, id.key)
	}
	a.mu.Unlock()
	a.save()
	http.SetCookie(w, &http.Cookie{Name: "mc_session", Path: "/", MaxAge: -1})
	reply(w, map[string]string{"ok": "Signed out"})
}

func (a *App) me(w http.ResponseWriter, r *http.Request) {
	id := who(r)
	reply(w, map[string]any{"name": id.Name, "role": id.Role, "mustChange": id.MustChange, "local": id.key == ""})
}

func (a *App) changePassword(w http.ResponseWriter, r *http.Request) {
	var in struct{ Old, New string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Old) > 200 {
		fail(w, 400, "bad request body")
		return
	}
	id := who(r)
	a.mu.Lock()
	p := a.st.Users[id.Name]
	if p == nil {
		a.mu.Unlock()
		fail(w, 400, "local mode has no password")
		return
	}
	u := *p
	a.mu.Unlock()
	if !u.check(in.Old) {
		fail(w, 403, "Your current password is wrong.")
		return
	}
	if in.Old == in.New {
		fail(w, 400, "Pick a password that is different from the current one.")
		return
	}
	n := u
	if err := n.setPassword(in.New); err != nil {
		fail(w, 400, err.Error())
		return
	}
	a.mu.Lock()
	cur := a.st.Users[id.Name]
	if cur == nil || cur.Hash != u.Hash {
		a.mu.Unlock()
		fail(w, 409, "The account changed meanwhile. Try again.")
		return
	}
	cur.Salt, cur.Hash, cur.Iter, cur.MustChange = n.Salt, n.Hash, n.Iter, false
	a.dropSessions(id.Name, id.key)
	a.mu.Unlock()
	a.save()
	reply(w, map[string]string{"ok": "Password changed. Your other devices were signed out."})
}

func (a *App) listUsers(w http.ResponseWriter, _ *http.Request) {
	type row struct {
		Name       string    `json:"name"`
		Role       string    `json:"role"`
		MustChange bool      `json:"mustChange"`
		LastLogin  time.Time `json:"lastLogin"`
	}
	out := []row{}
	a.mu.Lock()
	for _, k := range slices.Sorted(maps.Keys(a.st.Users)) {
		u := a.st.Users[k]
		out = append(out, row{u.Name, u.Role, u.MustChange, u.LastLogin})
	}
	a.mu.Unlock()
	reply(w, out)
}

// putUser creates a person, or changes their role or password. An empty
// password on an existing person leaves it alone.
func (a *App) putUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var in struct {
		Role, Password string
		Create         bool
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		fail(w, 400, "bad request body")
		return
	}
	if !userName.MatchString(name) || !slices.Contains(roles, in.Role) {
		fail(w, 400, "Names use lowercase letters, digits, dots and dashes; the role is viewer, operator or admin.")
		return
	}
	var fresh User
	if in.Password != "" || in.Create {
		if err := fresh.setPassword(in.Password); err != nil {
			fail(w, 400, err.Error())
			return
		}
	}
	id := who(r)
	if id.key == "" {
		fail(w, 400, "Local mode has no accounts. Set ADMIN_PASSWORD to turn them on.")
		return
	}
	a.mu.Lock()
	err := func() error {
		u := a.st.Users[name]
		if in.Create != (u == nil) {
			if in.Create {
				return errors.New("that name is taken")
			}
			return errors.New("no such person")
		}
		if u == nil {
			u = &User{Name: name, Created: time.Now()}
			a.st.Users[name] = u
		} else if u.Role == "admin" && in.Role != "admin" && a.admins() == 1 {
			return errors.New("that is the only admin")
		}
		if u.Role != in.Role {
			a.audit(id.Name, fmt.Sprintf("%s is now %s", name, in.Role))
		}
		u.Role = in.Role
		if fresh.Hash != "" {
			u.Salt, u.Hash, u.Iter, u.MustChange = fresh.Salt, fresh.Hash, fresh.Iter, name != id.Name
			a.dropSessions(name, id.key)
			delete(a.fails, name)
			a.audit(id.Name, "Password set for "+name)
		}
		return nil
	}()
	a.mu.Unlock()
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	a.save()
	reply(w, map[string]string{"ok": name + " saved"})
}

func (a *App) deleteUser(w http.ResponseWriter, r *http.Request) {
	name, id := r.PathValue("name"), who(r)
	a.mu.Lock()
	u := a.st.Users[name]
	if u == nil || name == id.Name || u.Role == "admin" && a.admins() == 1 {
		a.mu.Unlock()
		fail(w, 409, "You can't remove yourself, the only admin, or someone who isn't there.")
		return
	}
	delete(a.st.Users, name)
	a.dropSessions(name, "")
	a.audit(id.Name, name+"'s account removed")
	a.mu.Unlock()
	a.save()
	reply(w, map[string]string{"ok": name + " removed"})
}

func (a *App) admins() (n int) {
	for _, u := range a.st.Users {
		if u.Role == "admin" {
			n++
		}
	}
	return
}

// audit records a change that isn't about one miner. Caller holds mu.
func (a *App) audit(by, text string) {
	a.event(&miner{cfg: MinerCfg{Name: "Portal"}}, "command", text+" (by "+by+")", time.Now(), false)
}
