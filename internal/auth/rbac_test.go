package auth

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuiltinRoles(t *testing.T) {
	var p *Policy
	perms := func(role string) []string { g, _ := p.Grant(role, nil); return g.Permissions }

	viewer := perms("viewer")
	if !slices.Contains(viewer, "backups:view") || !slices.Contains(viewer, "logs:view") || slices.Contains(viewer, "backups:create") {
		t.Fatalf("viewer: %v", viewer)
	}
	op := perms("operator")
	for _, want := range []string{"backups:create", "restores:create", "restores:delete", "schedules:run", "schedules:pause", "notifiers:test", "secrets:create"} {
		if !slices.Contains(op, want) {
			t.Errorf("operator misses %s", want)
		}
	}
	for _, not := range []string{"backups:delete", "schedules:create", "storagelocations:create", "notifiers:delete"} {
		if slices.Contains(op, not) {
			t.Errorf("operator must not have %s", not)
		}
	}
	n := 0
	for _, verbs := range resourceVerbs {
		n += len(verbs)
	}
	if got := len(perms("admin")); got != n {
		t.Fatalf("admin has %d of %d permissions", got, n)
	}
}

func TestPolicyAccess(t *testing.T) {
	p := &Policy{
		DefaultRole: "viewer",
		Roles: []RoleDefinition{{Name: "restorer", Rules: []Rule{
			{Resources: []string{"backups", "restores"}, Verbs: []string{"view"}},
			{Resources: []string{"restores"}, Verbs: []string{"create"}},
		}}},
		RoleBindings: []RoleBinding{
			{Role: "admin", Groups: []string{"platform"}},
			{Role: "operator", Groups: []string{"db-team"}, Namespaces: []string{"db", "db-*"}},
			{Role: "restorer", Users: []string{"dba@example.com"}, Namespaces: []string{"web"}},
		},
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		id   Identity
		ns   string
		perm string
		want bool
	}{
		{Identity{Name: "nobody"}, "db", "backups:view", true},
		{Identity{Name: "nobody"}, "db", "backups:create", false},
		{Identity{Name: "x", Groups: []string{"platform"}}, "anything", "backups:delete", true},
		{Identity{Name: "x", Groups: []string{"db-team"}}, "db", "backups:create", true},
		{Identity{Name: "x", Groups: []string{"db-team"}}, "db-stage", "schedules:run", true},
		{Identity{Name: "x", Groups: []string{"db-team"}}, "db", "backups:delete", false},
		{Identity{Name: "x", Groups: []string{"db-team"}}, "web", "backups:create", false},
		// A namespaced grant never applies to "all namespaces".
		{Identity{Name: "x", Groups: []string{"db-team"}}, "", "backups:create", false},
		{Identity{Name: "dba@example.com"}, "web", "restores:create", true},
		{Identity{Name: "dba@example.com"}, "web", "backups:create", false},
		{Identity{Name: "dba@example.com"}, "db", "restores:create", false},
	}
	for _, c := range cases {
		if got := p.Access(&c.id).Allowed(c.ns, c.perm); got != c.want {
			t.Errorf("%v %s in %q: got %v want %v", c.id, c.perm, c.ns, got, c.want)
		}
	}

	if a := (&Policy{}).Access(&Identity{Name: "x"}); len(a) != 0 || a.Allowed("db", "backups:view") {
		t.Fatalf("empty policy must grant nothing, got %v", a)
	}
	ro := p.Access(&Identity{Name: "x", Groups: []string{"platform"}}).ViewOnly()
	if ro.Allowed("db", "backups:delete") || !ro.Allowed("db", "backups:view") {
		t.Fatalf("viewOnly: %v", ro)
	}
}

func TestPolicyValidate(t *testing.T) {
	rule := []Rule{{Resources: []string{"backups"}, Verbs: []string{"view"}}}
	for want, p := range map[string]Policy{
		"unknown role \"root\"":       {DefaultRole: "root"},
		"needs users or groups":       {RoleBindings: []RoleBinding{{Role: "admin"}}},
		"unknown role \"\"":           {RoleBindings: []RoleBinding{{Role: "", Users: []string{"a"}}}},
		"bad namespace pattern":       {RoleBindings: []RoleBinding{{Role: "viewer", Users: []string{"a"}, Namespaces: []string{"[bad"}}}},
		"is a built-in role":          {Roles: []RoleDefinition{{Name: "admin", Rules: rule}}},
		"defined twice":               {Roles: []RoleDefinition{{Name: "a", Rules: rule}, {Name: "a", Rules: rule}}},
		"needs at least one rule":     {Roles: []RoleDefinition{{Name: "a"}}},
		"unknown resource \"backup\"": {Roles: []RoleDefinition{{Name: "a", Rules: []Rule{{Resources: []string{"backup"}, Verbs: []string{"view"}}}}}},
		"verb \"pause\" does not apply": {Roles: []RoleDefinition{{Name: "a", Rules: []Rule{
			{Resources: []string{"backups"}, Verbs: []string{"pause"}}}}}},
	} {
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
}

func TestLoadPolicy(t *testing.T) {
	f := filepath.Join(t.TempDir(), "rbac.yaml")
	yaml := `
roles:
  - name: restorer
    rules:
      - resources: [restores]
        verbs: [view, create]
roleBindings:
  - role: restorer
    groups: [db-team]
    namespaces: [db]
`
	if err := os.WriteFile(f, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(f)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := p.Grant("restorer", nil)
	if !ok || !slices.Equal(g.Permissions, []string{"restores:create", "restores:view"}) {
		t.Fatalf("got %+v", g)
	}
	// Typos are errors, not silently ignored bindings.
	if err := os.WriteFile(f, []byte("roleBinding: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(f); err == nil {
		t.Fatal("expected error for unknown field")
	}
}
