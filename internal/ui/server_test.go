package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	planbv1 "github.com/sina-devel/planb/api/v1alpha1"
	"github.com/sina-devel/planb/internal/auth"
)

// testProvider signs in whoever the X-Test-Identity header names, and serves /auth/test and a logout URL.
type testProvider struct{}

func (testProvider) Name() string { return "test" }

func (testProvider) Authenticate(r *http.Request) *auth.Identity {
	id := &auth.Identity{}
	if json.Unmarshal([]byte(r.Header.Get("X-Test-Identity")), id) != nil {
		return nil
	}
	return id
}

func (testProvider) Challenge(w http.ResponseWriter, r *http.Request) {
	auth.LoginChallenge(w, r, "/auth/test")
}

func (testProvider) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/test", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("login page")) })
}

func (testProvider) LogoutURL() string { return "/auth/test/logout" }

func testServer(t *testing.T) *Server {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(planbv1.AddToScheme(s))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(
		&planbv1.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "b1"}},
		&planbv1.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "b2"}},
	).Build()
	return &Server{Client: c, Auth: testProvider{}, Policy: &auth.Policy{RoleBindings: []auth.RoleBinding{
		{Role: "viewer", Groups: []string{"devs"}, Namespaces: []string{"db"}},
		{Role: "operator", Groups: []string{"db-ops"}, Namespaces: []string{"db"}},
	}}}
}

func signedIn(req *http.Request, id auth.Identity) *http.Request {
	raw, _ := json.Marshal(id)
	req.Header.Set("X-Test-Identity", string(raw))
	return req
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestSignInRequired(t *testing.T) {
	h := testServer(t).Handler()

	if w := do(h, httptest.NewRequest("GET", "/api/overview", nil)); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `"login":"/auth/test"`) {
		t.Fatalf("api without session: %d %s", w.Code, w.Body)
	}
	if w := do(h, httptest.NewRequest("GET", "/", nil)); w.Code != http.StatusFound || w.Header().Get("Location") != "/auth/test" {
		t.Fatalf("page without session: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := do(h, httptest.NewRequest("GET", "/healthz", nil)); w.Code != http.StatusOK {
		t.Fatalf("healthz: %d", w.Code)
	}
	// The provider's own routes are served without a session.
	if w := do(h, httptest.NewRequest("GET", "/auth/test", nil)); w.Body.String() != "login page" {
		t.Fatalf("provider route: %d %s", w.Code, w.Body)
	}
	w := do(h, signedIn(httptest.NewRequest("GET", "/api/config", nil), auth.Identity{Name: "a", Groups: []string{"devs"}}))
	if !strings.Contains(w.Body.String(), `"auth":"test"`) || !strings.Contains(w.Body.String(), `"logoutURL":"/auth/test/logout"`) {
		t.Fatalf("config: %s", w.Body)
	}
}

func TestRoleEnforcement(t *testing.T) {
	srv := testServer(t)
	h := srv.Handler()
	viewer := auth.Identity{Name: "v@example.com", Groups: []string{"devs"}}
	operator := auth.Identity{Name: "o@example.com", Groups: []string{"db-ops"}}

	// The overview only shows namespaces the user may view.
	w := do(h, signedIn(httptest.NewRequest("GET", "/api/overview", nil), viewer))
	var ov struct{ Backups []planbv1.Backup }
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil || w.Code != http.StatusOK {
		t.Fatalf("overview: %d %s", w.Code, w.Body)
	}
	if len(ov.Backups) != 1 || ov.Backups[0].Namespace != "db" {
		t.Fatalf("viewer sees %v", ov.Backups)
	}
	w = do(h, signedIn(httptest.NewRequest("GET", "/api/overview?namespace=web", nil), viewer))
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil || len(ov.Backups) != 0 {
		t.Fatalf("overview of a namespace the viewer cannot see: %d %s", w.Code, w.Body)
	}

	create := `{"namespace":"db","name":"manual","spec":{"storageLocation":"default"}}`
	if w := do(h, signedIn(httptest.NewRequest("POST", "/api/backups", strings.NewReader(create)), viewer)); w.Code != http.StatusForbidden {
		t.Fatalf("viewer create: %d", w.Code)
	}
	if w := do(h, signedIn(httptest.NewRequest("POST", "/api/backups", strings.NewReader(create)), operator)); w.Code != http.StatusCreated {
		t.Fatalf("operator create: %d %s", w.Code, w.Body)
	}
	webCreate := strings.Replace(create, `"db"`, `"web"`, 1)
	if w := do(h, signedIn(httptest.NewRequest("POST", "/api/backups", strings.NewReader(webCreate)), operator)); w.Code != http.StatusForbidden {
		t.Fatalf("operator create in other namespace: %d", w.Code)
	}
	// Deleting a backup deletes its data: admin only.
	if w := do(h, signedIn(httptest.NewRequest("DELETE", "/api/backups/db/b1", nil), operator)); w.Code != http.StatusForbidden {
		t.Fatalf("operator delete: %d", w.Code)
	}
	// Secrets are created only after the role check.
	withSecret := `{"namespace":"db","name":"s","secrets":[{"name":"creds","data":{"k":"v"}}],"spec":{"s3":{"endpoint":"x","bucket":"y"}}}`
	if w := do(h, signedIn(httptest.NewRequest("POST", "/api/storagelocations", strings.NewReader(withSecret)), operator)); w.Code != http.StatusForbidden {
		t.Fatalf("operator create location: %d", w.Code)
	}

	cross := signedIn(httptest.NewRequest("POST", "/api/backups", strings.NewReader(create)), operator)
	cross.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := do(h, cross); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site write: %d", w.Code)
	}

	srv.ReadOnly = true
	h = srv.Handler()
	if w := do(h, signedIn(httptest.NewRequest("POST", "/api/backups", strings.NewReader(create)), operator)); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "read-only") {
		t.Fatalf("read-only create: %d %s", w.Code, w.Body)
	}
}

func TestBasicAuthRole(t *testing.T) {
	srv := testServer(t)
	srv.Auth, srv.Policy = &auth.Basic{Username: "admin", Password: "secret", Role: "viewer"}, nil
	h := srv.Handler()

	if w := do(h, httptest.NewRequest("GET", "/api/overview", nil)); w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("no credentials: %d", w.Code)
	}
	req := httptest.NewRequest("DELETE", "/api/backups/db/b1", nil)
	req.SetBasicAuth("admin", "secret")
	if w := do(h, req); w.Code != http.StatusForbidden {
		t.Fatalf("viewer delete: %d", w.Code)
	}
	req = httptest.NewRequest("GET", "/api/config", nil)
	req.SetBasicAuth("admin", "secret")
	w := do(h, req)
	if !strings.Contains(w.Body.String(), `"role":"viewer"`) || !strings.Contains(w.Body.String(), `"auth":"basic"`) {
		t.Fatalf("config: %s", w.Body)
	}
}

func TestCustomRole(t *testing.T) {
	srv := testServer(t)
	srv.Policy = &auth.Policy{
		Roles: []auth.RoleDefinition{{Name: "restorer", Rules: []auth.Rule{
			{Resources: []string{"backups", "restores"}, Verbs: []string{"view"}},
			{Resources: []string{"restores"}, Verbs: []string{"create"}},
		}}},
		RoleBindings: []auth.RoleBinding{{Role: "restorer", Groups: []string{"dba"}, Namespaces: []string{"db"}}},
	}
	if err := srv.Policy.Validate(); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	dba := auth.Identity{Name: "d@example.com", Groups: []string{"dba"}}
	post := func(path, body string) *httptest.ResponseRecorder {
		return do(h, signedIn(httptest.NewRequest("POST", path, strings.NewReader(body)), dba))
	}

	if w := post("/api/restores", `{"namespace":"db","name":"r1","spec":{"backupName":"b1"}}`); w.Code != http.StatusCreated {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	if w := post("/api/backups", `{"namespace":"db","name":"m","spec":{"storageLocation":"default"}}`); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "backups:create") {
		t.Fatalf("backup: %d %s", w.Code, w.Body)
	}
	// Creating credentials needs secrets:create as well.
	if w := post("/api/restores", `{"namespace":"db","name":"r2","secrets":[{"name":"s","data":{"k":"v"}}],"spec":{"backupName":"b1"}}`); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "secrets:create") {
		t.Fatalf("restore with secret: %d %s", w.Code, w.Body)
	}
	// Logs are a separate permission.
	if w := do(h, signedIn(httptest.NewRequest("GET", "/api/logs/db/job", nil), dba)); w.Code != http.StatusForbidden {
		t.Fatalf("logs: %d", w.Code)
	}
}
