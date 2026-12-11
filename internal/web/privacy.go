package web

import (
	"context"
	"net/http"
)

// preferences are a person's lasting opt-outs, as the API's
// /api/v1/me/preferences keeps them: "on" or "off" each.
type preferences struct {
	Memory string `json:"memory"`
	Chat   string `json:"chat"`
}

// privacy is the Privacy section of Mine. Offered is false when the
// server does not keep preferences.
type privacy struct {
	Offered            bool
	MemoryOff, ChatOff bool
	Saved              bool
}

// privacyOf reads the viewer's preferences; a server without them leaves
// the switches out.
func (w *Web) privacyOf(ctx context.Context, v *viewer) (privacy, error) {
	var p preferences
	err := w.api(v).do(ctx, "GET", "/api/v1/me/preferences", nil, nil, &p)
	switch statusOf(err) {
	case 0:
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return privacy{}, nil
	}
	if err != nil {
		return privacy{}, err
	}
	return privacy{Offered: true, MemoryOff: p.Memory == "off", ChatOff: p.Chat == "off"}, nil
}

// handlePreferences saves the Privacy switches: a ticked switch turns its
// thing off.
func (w *Web) handlePreferences(rw http.ResponseWriter, r *http.Request, v *viewer) {
	onOff := func(name string) string {
		if r.PostFormValue(name) == "off" {
			return "off"
		}
		return "on"
	}
	p := preferences{Memory: onOff("memory"), Chat: onOff("chat")}
	if err := w.api(v).do(r.Context(), "PUT", "/api/v1/me/preferences", nil, p, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, "/me?saved=privacy#privacy-h", http.StatusSeeOther)
}
