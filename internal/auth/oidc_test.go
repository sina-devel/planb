package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// fakeIdP is a minimal OpenID provider that signs in one user.
type fakeIdP struct {
	*httptest.Server
	key       *rsa.PrivateKey
	nonce     string // from the last authorization request
	challenge string
	claims    map[string]any
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &fakeIdP{key: key}
	mux := http.NewServeMux()
	idp.Server = httptest.NewServer(mux)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
			"jwks_uri": idp.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
			"end_session_endpoint": idp.URL + "/logout",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("code") != "good-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != idp.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
		claims := map[string]any{"iss": idp.URL, "aud": "planb", "sub": "u1", "nonce": idp.nonce,
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
		maps.Copy(claims, idp.claims)
		raw, _ := jwt.Signed(signer).Claims(claims).Serialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw})
	})
	t.Cleanup(idp.Close)
	return idp
}

func TestOIDCLoginFlow(t *testing.T) {
	idp := newFakeIdP(t)
	idp.claims = map[string]any{"email": "dba@example.com", "groups": []string{"db-team", "other"}}
	o, err := NewOIDC(OIDCConfig{IssuerURL: idp.URL, ClientID: "planb", ClientSecret: "s",
		RedirectURL: "https://planb.example.com/auth/callback"}, NewSessions([]byte("k"), time.Hour, true))
	if err != nil {
		t.Fatal(err)
	}
	h := testHandler(o)

	// 1. /auth/login redirects to the provider with state, nonce and a PKCE challenge. The provider is discovered
	// during this request; it must keep working after the request's context is gone.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := do(h, httptest.NewRequest("GET", "/auth/login", nil).WithContext(ctx))
	if w.Code != http.StatusFound {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	loc, _ := url.Parse(w.Header().Get("Location"))
	q := loc.Query()
	if !strings.HasPrefix(loc.String(), idp.URL+"/auth") || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
		t.Fatalf("bad redirect %s", loc)
	}
	idp.nonce, idp.challenge = q.Get("nonce"), q.Get("code_challenge")
	login := w.Result().Cookies()[0]

	callback := func(query string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/auth/callback?"+query, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		return do(h, req)
	}
	// 2. A forged state, a missing login cookie or a bad code are refused.
	if w := callback("state=forged&code=good-code", login); w.Code != http.StatusUnauthorized {
		t.Fatalf("forged state: %d", w.Code)
	}
	if w := callback("state=" + q.Get("state") + "&code=good-code"); w.Code != http.StatusUnauthorized {
		t.Fatalf("no login cookie: %d", w.Code)
	}
	if w := callback("state="+q.Get("state")+"&code=bad", login); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad code: %d", w.Code)
	}

	// 3. The real callback sets a session that carries the user's groups.
	w = callback("state="+q.Get("state")+"&code=good-code", login)
	if w.Code != http.StatusFound {
		t.Fatalf("callback: %d %s", w.Code, w.Body)
	}
	var sess, idToken *http.Cookie
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case sessionCookie:
			sess = c
		case idTokenCookie:
			idToken = c
		}
	}
	if sess == nil || !sess.HttpOnly || !sess.Secure || sess.SameSite != http.SameSiteLaxMode || idToken == nil || !idToken.HttpOnly {
		t.Fatalf("session cookie: %+v", sess)
	}
	req := httptest.NewRequest("GET", "/api/whoami", nil)
	req.AddCookie(sess)
	w = do(h, req)
	if w.Body.String() != `{"name":"dba@example.com","groups":["db-team","other"]}`+"\n" {
		t.Fatalf("identity: %s", w.Body)
	}

	// 4. A token for someone else's sign-in (wrong nonce) is refused.
	idp.nonce = "other"
	w = do(h, httptest.NewRequest("GET", "/auth/login", nil))
	loc, _ = url.Parse(w.Header().Get("Location"))
	idp.challenge = loc.Query().Get("code_challenge")
	if w := callback("state="+loc.Query().Get("state")+"&code=good-code", w.Result().Cookies()[0]); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong nonce: %d", w.Code)
	}

	// 5. Logout clears the session and ends the provider session, passing the ID token as a hint so the provider
	// does not ask for confirmation.
	req = httptest.NewRequest("GET", "/auth/logout", nil)
	req.AddCookie(sess)
	req.AddCookie(idToken)
	w = do(h, req)
	loc, _ = url.Parse(w.Header().Get("Location"))
	if !strings.HasPrefix(loc.String(), idp.URL+"/logout?") || loc.Query().Get("id_token_hint") != idToken.Value {
		t.Fatalf("logout redirect: %s", loc)
	}
	for _, c := range w.Result().Cookies() {
		if c.MaxAge >= 0 {
			t.Fatalf("logout must delete %s: %+v", c.Name, c)
		}
	}
}

// testHandler serves a provider's routes and /api/whoami, which returns the caller or the provider's challenge.
func testHandler(p Provider) http.Handler {
	mux := http.NewServeMux()
	if r, ok := p.(Router); ok {
		r.Routes(mux)
	}
	whoami := func(w http.ResponseWriter, r *http.Request) {
		id := p.Authenticate(r)
		if id == nil {
			p.Challenge(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(id)
	}
	mux.HandleFunc("GET /api/whoami", whoami)
	mux.HandleFunc("GET /", whoami)
	return mux
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestOIDCChallenge(t *testing.T) {
	o, err := NewOIDC(OIDCConfig{IssuerURL: "https://idp", ClientID: "c", RedirectURL: "https://ui/auth/callback"}, NewSessions([]byte("k"), 0, true))
	if err != nil {
		t.Fatal(err)
	}
	h := testHandler(o)
	if w := do(h, httptest.NewRequest("GET", "/api/whoami", nil)); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `"login":"/auth/login"`) {
		t.Fatalf("api: %d %s", w.Code, w.Body)
	}
	if w := do(h, httptest.NewRequest("GET", "/", nil)); w.Code != http.StatusFound || w.Header().Get("Location") != "/auth/login" {
		t.Fatalf("page: %d %s", w.Code, w.Header().Get("Location"))
	}
	if o.LogoutURL() != "/auth/logout" || o.Name() != "oidc" {
		t.Fatal("logout URL / name")
	}
}

func TestIdentityFromClaims(t *testing.T) {
	o, err := NewOIDC(OIDCConfig{IssuerURL: "https://idp", ClientID: "c", RedirectURL: "https://ui/auth/callback"}, NewSessions([]byte("k"), 0, true))
	if err != nil {
		t.Fatal(err)
	}
	id, err := o.identityFromClaims(map[string]any{"sub": "123", "email": "a@example.com", "groups": []any{"g1", "g2"}})
	if err != nil || id.Name != "a@example.com" || len(id.Groups) != 2 {
		t.Fatalf("got %+v %v", id, err)
	}
	if _, err := o.identityFromClaims(map[string]any{"sub": "123", "email": "a@example.com", "email_verified": false}); err == nil {
		t.Fatal("unverified email must be refused")
	}
	if id, _ := o.identityFromClaims(map[string]any{"sub": "123", "groups": "solo"}); id.Name != "123" || id.Groups[0] != "solo" {
		t.Fatalf("fallback to sub: %+v", id)
	}
}
