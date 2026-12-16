// Package auth signs users in to the planb UI and decides what they may do.
//
// A Provider authenticates a request and returns an Identity. A Policy then turns any Identity into Access, the
// permissions the user has in each namespace, the same way for every provider. To add a sign-in method, implement
// Provider (and Router or LogoutProvider when it needs its own endpoints); a provider with a login page can keep
// its users signed in with Sessions.
package auth

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Identity is a signed-in user.
type Identity struct {
	// Name identifies the user in role bindings.
	Name string `json:"name"`
	// Groups are matched by the groups of role bindings.
	Groups []string `json:"groups,omitempty"`
	// Roles are granted by the provider itself, in all namespaces, on top of the Policy's role bindings.
	Roles []string `json:"roles,omitempty"`
}

// Provider authenticates requests to the UI.
type Provider interface {
	// Name identifies the sign-in method in /api/config, such as "basic" or "oidc".
	Name() string
	// Authenticate returns the caller, or nil when the request is not signed in.
	Authenticate(r *http.Request) *Identity
	// Challenge answers a request that is not signed in, for example by asking for credentials or by sending
	// the browser to a login page.
	Challenge(w http.ResponseWriter, r *http.Request)
}

// Router is implemented by providers that serve their own endpoints, under /auth/.
type Router interface {
	Routes(mux *http.ServeMux)
}

// LogoutProvider is implemented by providers that can sign a user out.
type LogoutProvider interface {
	// LogoutURL is where the UI's "Sign out" link points.
	LogoutURL() string
}

// LoginChallenge answers requests that are not signed in for providers with a login page: API calls get a 401
// with the login URL in the JSON body, so the page can go there; other requests are redirected to it.
func LoginChallenge(w http.ResponseWriter, r *http.Request, loginURL string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not signed in", "login": loginURL})
		return
	}
	http.Redirect(w, r, loginURL, http.StatusFound)
}
