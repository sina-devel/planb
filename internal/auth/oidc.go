package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	loginCookie = "planb_login"
	// idTokenCookie keeps the ID token for the id_token_hint of the provider logout.
	idTokenCookie = "planb_id_token"
)

// OIDCConfig configures sign-in with an OpenID Connect provider.
type OIDCConfig struct {
	IssuerURL    string
	ClientID     string
	ClientSecret string
	// RedirectURL is the UI's external URL followed by /auth/callback.
	RedirectURL string
	// Scopes requested besides "openid" (default profile, email).
	Scopes []string
	// UsernameClaim identifies the user in role bindings (default "email", falls back to "sub").
	UsernameClaim string
	// GroupsClaim lists the user's groups (default "groups").
	GroupsClaim string
}

// OIDC signs users in with the authorization code flow (with PKCE) and keeps them in Sessions.
type OIDC struct {
	cfg      OIDCConfig
	sessions *Sessions

	mu       sync.Mutex
	provider *oidc.Provider
}

// NewOIDC checks the configuration. The provider is discovered on first use, so the UI starts even when the
// provider is down.
func NewOIDC(cfg OIDCConfig, sessions *Sessions) (*OIDC, error) {
	if cfg.IssuerURL == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("OIDC needs an issuer URL, a client ID and a redirect URL")
	}
	if _, err := url.Parse(cfg.RedirectURL); err != nil {
		return nil, fmt.Errorf("redirect URL: %w", err)
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"profile", "email"}
	}
	if cfg.UsernameClaim == "" {
		cfg.UsernameClaim = "email"
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	return &OIDC{cfg: cfg, sessions: sessions}, nil
}

func (*OIDC) Name() string { return "oidc" }

func (o *OIDC) Authenticate(r *http.Request) *Identity { return o.sessions.Load(r) }

func (*OIDC) Challenge(w http.ResponseWriter, r *http.Request) { LoginChallenge(w, r, "/auth/login") }

func (o *OIDC) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", o.login)
	mux.HandleFunc("GET /auth/callback", o.callback)
	mux.HandleFunc("GET /auth/logout", o.logout)
}

func (*OIDC) LogoutURL() string { return "/auth/logout" }

// httpClient talks to the provider.
var httpClient = &http.Client{Timeout: 15 * time.Second}

func (o *OIDC) getProvider(ctx context.Context) (*oidc.Provider, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider == nil {
		// The provider keeps this context to fetch signing keys later, so it must outlive the request.
		pctx := oidc.ClientContext(context.WithoutCancel(ctx), httpClient)
		p, err := oidc.NewProvider(pctx, o.cfg.IssuerURL)
		if err != nil {
			return nil, fmt.Errorf("discovering OIDC provider %s: %w", o.cfg.IssuerURL, err)
		}
		o.provider = p
	}
	return o.provider, nil
}

func (o *OIDC) oauth2Config(p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     o.cfg.ClientID,
		ClientSecret: o.cfg.ClientSecret,
		RedirectURL:  o.cfg.RedirectURL,
		Endpoint:     p.Endpoint(),
		Scopes:       append([]string{oidc.ScopeOpenID}, o.cfg.Scopes...),
	}
}

type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Expires  int64  `json:"exp"`
}

func randomString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// login redirects to the provider.
func (o *OIDC) login(w http.ResponseWriter, r *http.Request) {
	p, err := o.getProvider(r.Context())
	if err != nil {
		slog.Error("oidc login", "error", err)
		http.Error(w, "the identity provider is not reachable", http.StatusBadGateway)
		return
	}
	ls := loginState{State: randomString(), Nonce: randomString(), Verifier: oauth2.GenerateVerifier(),
		Expires: time.Now().Add(10 * time.Minute).Unix()}
	v, err := o.sessions.Sign(ls)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	o.sessions.SetCookie(w, loginCookie, v, 10*time.Minute)
	http.Redirect(w, r, o.oauth2Config(p).AuthCodeURL(ls.State, oidc.Nonce(ls.Nonce), oauth2.S256ChallengeOption(ls.Verifier)), http.StatusFound)
}

// callback finishes the sign-in and starts the session.
func (o *OIDC) callback(w http.ResponseWriter, r *http.Request) {
	id, rawID, err := o.exchange(r)
	if err != nil {
		slog.Warn("oidc sign-in failed", "error", err)
		http.Error(w, "sign-in failed: "+err.Error(), http.StatusUnauthorized)
		return
	}
	if err := o.sessions.Save(w, *id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	o.sessions.SetCookie(w, loginCookie, "", 0)
	// Without the hint some providers (Keycloak) ask the user to confirm the logout.
	if len(rawID) <= maxCookieValue {
		o.sessions.SetCookie(w, idTokenCookie, rawID, o.sessions.TTL())
	}
	slog.Info("signed in", "user", id.Name, "groups", id.Groups)
	http.Redirect(w, r, "/", http.StatusFound)
}

// exchange finishes the authorization code flow and returns the user and the raw ID token.
func (o *OIDC) exchange(r *http.Request) (*Identity, string, error) {
	ctx := oidc.ClientContext(r.Context(), httpClient)
	if e := r.URL.Query().Get("error"); e != "" {
		return nil, "", fmt.Errorf("%s: %s", e, r.URL.Query().Get("error_description"))
	}
	c, err := r.Cookie(loginCookie)
	if err != nil {
		return nil, "", errors.New("no sign-in in progress (cookies blocked, or it took longer than 10 minutes)")
	}
	ls := &loginState{}
	if err := o.sessions.Verify(c.Value, ls); err != nil || time.Now().Unix() >= ls.Expires {
		return nil, "", errors.New("sign-in expired, try again")
	}
	if r.URL.Query().Get("state") != ls.State {
		return nil, "", errors.New("state mismatch")
	}
	p, err := o.getProvider(ctx)
	if err != nil {
		return nil, "", err
	}
	conf := o.oauth2Config(p)
	tok, err := conf.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(ls.Verifier))
	if err != nil {
		return nil, "", fmt.Errorf("exchanging code: %w", err)
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok {
		return nil, "", errors.New("no id_token in token response")
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID}).Verify(ctx, rawID)
	if err != nil {
		return nil, "", fmt.Errorf("verifying id_token: %w", err)
	}
	if idt.Nonce != ls.Nonce {
		return nil, "", errors.New("nonce mismatch")
	}
	claims := map[string]any{}
	if err := idt.Claims(&claims); err != nil {
		return nil, "", err
	}
	if _, ok := claims[o.cfg.GroupsClaim]; !ok {
		// Some providers only return groups from the userinfo endpoint.
		if ui, err := p.UserInfo(ctx, conf.TokenSource(ctx, tok)); err == nil {
			extra := map[string]any{}
			if ui.Claims(&extra) == nil && extra["sub"] == claims["sub"] {
				claims[o.cfg.GroupsClaim] = extra[o.cfg.GroupsClaim]
			}
		}
	}
	id, err := o.identityFromClaims(claims)
	return id, rawID, err
}

func (o *OIDC) identityFromClaims(claims map[string]any) (*Identity, error) {
	id := &Identity{}
	id.Name, _ = claims[o.cfg.UsernameClaim].(string)
	if o.cfg.UsernameClaim == "email" && id.Name != "" {
		if v, ok := claims["email_verified"].(bool); ok && !v {
			return nil, fmt.Errorf("email %s is not verified", id.Name)
		}
	}
	if id.Name == "" {
		id.Name, _ = claims["sub"].(string)
	}
	if id.Name == "" {
		return nil, errors.New("id_token has no username claim")
	}
	switch g := claims[o.cfg.GroupsClaim].(type) {
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok {
				id.Groups = append(id.Groups, s)
			}
		}
	case string:
		id.Groups = []string{g}
	}
	return id, nil
}

// logout clears the session and, when the provider supports it, ends the provider session too.
func (o *OIDC) logout(w http.ResponseWriter, r *http.Request) {
	o.sessions.Clear(w)
	o.sessions.SetCookie(w, idTokenCookie, "", 0)
	target := "/"
	if p, err := o.getProvider(r.Context()); err == nil {
		var meta struct {
			EndSession string `json:"end_session_endpoint"`
		}
		if p.Claims(&meta) == nil && meta.EndSession != "" {
			if u, err := url.Parse(o.cfg.RedirectURL); err == nil {
				q := url.Values{"client_id": {o.cfg.ClientID}, "post_logout_redirect_uri": {u.Scheme + "://" + u.Host + "/"}}
				if c, err := r.Cookie(idTokenCookie); err == nil && c.Value != "" {
					q.Set("id_token_hint", c.Value)
				}
				sep := "?"
				if strings.Contains(meta.EndSession, "?") {
					sep = "&"
				}
				target = meta.EndSession + sep + q.Encode()
			}
		}
	}
	http.Redirect(w, r, target, http.StatusFound)
}
