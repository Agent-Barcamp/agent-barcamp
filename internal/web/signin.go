package web

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"golang.org/x/oauth2"

	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// stateTTL is how long a started sign-in may take.
const stateTTL = 10 * time.Minute

// signInState travels in a sealed cookie from /auth/login to
// /auth/callback, so any replica can finish a sign-in another started.
type signInState struct {
	State    string    `json:"s"`
	Verifier string    `json:"v"`
	Nonce    string    `json:"n"`
	Return   string    `json:"r"`
	Expires  time.Time `json:"e"`
}

func setCookie(rw http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(rw, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// handleLogin starts the authorization code flow with PKCE.
func (w *Web) handleLogin(rw http.ResponseWriter, r *http.Request) {
	st := signInState{
		State: randomToken(), Verifier: oauth2.GenerateVerifier(), Nonce: randomToken(),
		Return: safeReturn(r.URL.Query().Get("return"), "/rooms"), Expires: time.Now().Add(stateTTL),
	}
	target, err := w.cfg.Client.AuthCodeURL(r.Context(), st.State, st.Verifier, st.Nonce)
	if err != nil {
		w.cfg.Log.Error("sign-in: identity provider unreachable", "err", err)
		w.message(rw, r, nil, http.StatusBadGateway, "Sign-in unavailable", "The identity provider does not answer. Try again later.")
		return
	}
	b, _ := json.Marshal(st)
	setCookie(rw, stateCookie, w.cfg.Sealer.Seal(b, purposeState), int(stateTTL/time.Second))
	http.Redirect(rw, r, target, http.StatusFound)
}

// handleCallback finishes the sign-in and creates the web session.
func (w *Web) handleCallback(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	refuse := func(text string) {
		w.message(rw, r, nil, http.StatusUnauthorized, "Sign-in failed", text)
	}
	c, err := r.Cookie(stateCookie)
	if err != nil {
		refuse("The sign-in was not started here or took too long. Sign in again.")
		return
	}
	setCookie(rw, stateCookie, "", -1)
	var st signInState
	raw, err := w.cfg.Sealer.Open(c.Value, purposeState)
	if err != nil || json.Unmarshal(raw, &st) != nil || time.Now().After(st.Expires) {
		refuse("The sign-in was not started here or took too long. Sign in again.")
		return
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(st.State)) != 1 {
		refuse("The answer of the identity provider does not belong to this sign-in.")
		return
	}
	if e := q.Get("error"); e != "" {
		refuse("The identity provider refused the sign-in: " + e + ".")
		return
	}
	claims, tokens, err := w.cfg.Client.Exchange(r.Context(), q.Get("code"), st.Verifier, st.Nonce)
	if err != nil {
		if !errors.Is(err, auth.ErrUnauthenticated) {
			w.cfg.Log.Error("sign-in failed", "err", err)
		}
		refuse("The identity provider's answer could not be verified.")
		return
	}
	if w.cfg.Group != "" && !(auth.Identity{Groups: claims.Groups}).Subject().InGroup(w.cfg.Group) {
		w.message(rw, r, nil, http.StatusForbidden, "No access", "Your account is not in the group that may use this web UI.")
		return
	}
	var refresh string
	if tokens.RefreshToken != "" {
		refresh = w.cfg.Sealer.Seal([]byte(tokens.RefreshToken), auth.PurposeRefreshToken)
	}
	id := randomToken()
	err = w.cfg.Store.CreateWebSession(r.Context(), store.NewWebSession{
		IDHash: hashToken(id), Person: claims.Person, DisplayName: claims.DisplayName, Groups: claims.Groups,
		CSRFToken: randomToken(), RefreshToken: refresh, ExpiresAt: time.Now().Add(w.cfg.SessionTTL),
	})
	if err == nil {
		// A sign-in is the freshest word on the person's groups; their
		// workstations and other web sessions take it too.
		err = w.cfg.Store.SetPersonGroups(r.Context(), claims.Person, claims.DisplayName, claims.Groups)
	}
	if err != nil {
		w.cfg.Log.Error("sign-in: storing the session failed", "err", err)
		w.message(rw, r, nil, http.StatusInternalServerError, "Something went wrong", "Please sign in again.")
		return
	}
	setCookie(rw, sessionCookie, id, int(w.cfg.SessionTTL/time.Second))
	http.Redirect(rw, r, st.Return, http.StatusSeeOther)
}

// handleLogout ends the web session.
func (w *Web) handleLogout(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if err := w.cfg.Store.DeleteWebSession(r.Context(), v.idHash); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	setCookie(rw, sessionCookie, "", -1)
	http.Redirect(rw, r, "/signed-out", http.StatusSeeOther)
}

func (w *Web) handleSignedOut(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, http.StatusOK, "message", "Signed out", "", nil,
		messagePage{Heading: "Signed out", Text: "You are signed out of Agent Barcamp.", Back: "/auth/login", BackText: "Sign in again"})
}
