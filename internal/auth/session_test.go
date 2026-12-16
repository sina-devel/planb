package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// roundTrip saves id with s and returns a request carrying the resulting cookie.
func roundTrip(t *testing.T, s *Sessions, id Identity) *http.Request {
	t.Helper()
	w := httptest.NewRecorder()
	if err := s.Save(w, id); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/", nil)
	for _, c := range w.Result().Cookies() {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	return req
}

func TestSessions(t *testing.T) {
	s := NewSessions([]byte("key"), time.Hour, true)
	id := Identity{Name: "a@example.com", Groups: []string{"g"}}
	if got := s.Load(roundTrip(t, s, id)); got == nil || got.Name != id.Name || got.Groups[0] != "g" {
		t.Fatalf("load: %+v", got)
	}
	if NewSessions([]byte("other"), time.Hour, true).Load(roundTrip(t, s, id)) != nil {
		t.Fatal("a session signed with another key must be refused")
	}
	if expired := NewSessions([]byte("key"), -time.Minute, true); expired.Load(roundTrip(t, expired, id)) != nil {
		t.Fatal("expired session must be refused")
	}
	req := roundTrip(t, s, id)
	c, _ := req.Cookie(sessionCookie)
	payload, sig, _ := strings.Cut(c.Value, ".")
	tampered := httptest.NewRequest("GET", "/", nil)
	tampered.AddCookie(&http.Cookie{Name: sessionCookie, Value: payload + "x." + sig})
	if s.Load(tampered) != nil {
		t.Fatal("tampered session must be refused")
	}
	if s.Load(httptest.NewRequest("GET", "/", nil)) != nil {
		t.Fatal("no cookie, no session")
	}
}

func TestSessionsKeepGroup(t *testing.T) {
	s := NewSessions([]byte("key"), time.Hour, false)
	s.KeepGroup = func(g string) bool { return g == "admins" }
	id := Identity{Name: "a", Groups: []string{"admins"}}
	for i := range 300 {
		id.Groups = append(id.Groups, fmt.Sprintf("some-long-group-name-%d", i))
	}
	got := s.Load(roundTrip(t, s, id))
	if got == nil || len(got.Groups) != 1 || got.Groups[0] != "admins" {
		t.Fatalf("groups that do not fit must be trimmed to the kept ones: %+v", got)
	}
}

func TestBasicAndAnonymous(t *testing.T) {
	b := &Basic{Username: "admin", Password: "secret", Role: "viewer"}
	req := httptest.NewRequest("GET", "/", nil)
	if b.Authenticate(req) != nil {
		t.Fatal("no credentials")
	}
	req.SetBasicAuth("admin", "wrong")
	if b.Authenticate(req) != nil {
		t.Fatal("wrong password")
	}
	req.SetBasicAuth("admin", "secret")
	if id := b.Authenticate(req); id == nil || id.Name != "admin" || id.Roles[0] != "viewer" {
		t.Fatalf("basic: %+v", id)
	}
	w := httptest.NewRecorder()
	b.Challenge(w, req)
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("challenge: %d %v", w.Code, w.Header())
	}
	// Roles granted by the provider and role bindings add up.
	p := &Policy{RoleBindings: []RoleBinding{{Role: "admin", Users: []string{"admin"}, Namespaces: []string{"db"}}}}
	a := p.Access(b.Authenticate(req))
	if !a.Allowed("web", "backups:view") || a.Allowed("web", "backups:delete") || !a.Allowed("db", "backups:delete") {
		t.Fatalf("access: %+v", a)
	}
	if a := (*Policy)(nil).Access((&Anonymous{Role: "admin"}).Authenticate(req)); !a.Allowed("", "backups:delete") {
		t.Fatalf("anonymous: %+v", a)
	}
}
