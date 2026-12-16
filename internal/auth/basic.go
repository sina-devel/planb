package auth

import (
	"crypto/subtle"
	"net/http"
)

// Basic authenticates one user with HTTP basic auth.
type Basic struct {
	Username string
	Password string
	// Role is granted to the user in all namespaces.
	Role string
}

func (*Basic) Name() string { return "basic" }

func (b *Basic) Authenticate(r *http.Request) *Identity {
	u, p, ok := r.BasicAuth()
	if !ok || subtle.ConstantTimeCompare([]byte(u), []byte(b.Username)) != 1 ||
		subtle.ConstantTimeCompare([]byte(p), []byte(b.Password)) != 1 {
		return nil
	}
	return &Identity{Name: u, Roles: []string{b.Role}}
}

func (*Basic) Challenge(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("WWW-Authenticate", `Basic realm="planb"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// Anonymous lets every request in, for UIs behind their own authenticating proxy or reachable only through a
// port-forward.
type Anonymous struct {
	// Role is granted to everyone in all namespaces.
	Role string
}

func (*Anonymous) Name() string { return "none" }

func (a *Anonymous) Authenticate(*http.Request) *Identity { return &Identity{Roles: []string{a.Role}} }

func (*Anonymous) Challenge(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
