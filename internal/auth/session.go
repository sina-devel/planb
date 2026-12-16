package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	sessionCookie = "planb_session"
	// Browsers drop cookies above 4096 bytes; leave room for the name and attributes.
	maxCookieValue = 3800
)

// Sessions keeps signed-in users in an HMAC-signed, HttpOnly cookie, for providers with a login page.
type Sessions struct {
	key    []byte
	ttl    time.Duration
	secure bool
	// KeepGroup, when set, chooses the groups kept in a session whose groups do not fit in a cookie.
	KeepGroup func(group string) bool
}

// NewSessions returns sessions that last ttl (default 12h). All UI replicas need the same key; without one, a
// random key is used and sessions end when the UI restarts. secure marks the cookies Secure (for HTTPS).
func NewSessions(key []byte, ttl time.Duration, secure bool) *Sessions {
	if len(key) == 0 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
		slog.Warn("no session key set: sessions end when the UI restarts and do not work across replicas")
	}
	if ttl == 0 {
		ttl = 12 * time.Hour
	}
	sum := sha256.Sum256(key)
	return &Sessions{key: sum[:], ttl: ttl, secure: secure}
}

// TTL is how long a session lasts.
func (s *Sessions) TTL() time.Duration { return s.ttl }

type session struct {
	Identity
	Expires int64 `json:"exp"`
}

// Load returns the user of a request's session, or nil.
func (s *Sessions) Load(r *http.Request) *Identity {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	sess := &session{}
	if err := s.Verify(c.Value, sess); err != nil || time.Now().Unix() >= sess.Expires {
		return nil
	}
	return &sess.Identity
}

// Save starts a session for id.
func (s *Sessions) Save(w http.ResponseWriter, id Identity) error {
	sess := session{Identity: id, Expires: time.Now().Add(s.ttl).Unix()}
	v, err := s.Sign(sess)
	if err == nil && len(v) > maxCookieValue && s.KeepGroup != nil {
		// Too many groups for a cookie: keep only the ones that matter.
		var kept []string
		for _, g := range sess.Groups {
			if s.KeepGroup(g) {
				kept = append(kept, g)
			}
		}
		sess.Groups = kept
		v, err = s.Sign(sess)
	}
	if err != nil {
		return err
	}
	s.SetCookie(w, sessionCookie, v, s.ttl)
	return nil
}

// Clear ends the session of the browser.
func (s *Sessions) Clear(w http.ResponseWriter) { s.SetCookie(w, sessionCookie, "", 0) }

// Sign returns v as base64(json) "." base64(hmac), for cookies the browser must not change.
func (s *Sessions) Sign(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, s.key)
	m.Write(raw)
	enc := base64.RawURLEncoding
	return enc.EncodeToString(raw) + "." + enc.EncodeToString(m.Sum(nil)), nil
}

// Verify checks a value made by Sign and decodes it into v.
func (s *Sessions) Verify(signed string, v any) error {
	payload, sig, ok := strings.Cut(signed, ".")
	if !ok {
		return errors.New("malformed cookie")
	}
	enc := base64.RawURLEncoding
	raw, err1 := enc.DecodeString(payload)
	got, err2 := enc.DecodeString(sig)
	if err1 != nil || err2 != nil {
		return errors.New("malformed cookie")
	}
	m := hmac.New(sha256.New, s.key)
	m.Write(raw)
	if !hmac.Equal(got, m.Sum(nil)) {
		return errors.New("bad cookie signature")
	}
	return json.Unmarshal(raw, v)
}

// SetCookie sets an HttpOnly, SameSite=Lax cookie for maxAge; maxAge <= 0 deletes it.
func (s *Sessions) SetCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	c := &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(maxAge.Seconds()),
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	}
	if c.MaxAge <= 0 {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}
