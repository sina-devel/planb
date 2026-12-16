package auth

import (
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// Permissions are "resource:verb" pairs. resourceVerbs lists every resource and the verbs it supports.
var resourceVerbs = map[string][]string{
	"backups":          {"view", "create", "delete"},
	"restores":         {"view", "create", "delete"},
	"schedules":        {"view", "create", "delete", "run", "pause"},
	"storagelocations": {"view", "create", "delete"},
	"notifiers":        {"view", "create", "delete", "test"},
	// Logs of backup and restore Jobs.
	"logs": {"view"},
	// Credentials Secrets created together with an object from a UI form. The UI never reads Secrets.
	"secrets": {"create"},
}

// builtinRoles are always defined; custom roles cannot reuse their names.
var builtinRoles = []RoleDefinition{
	{Name: "viewer", Description: "See all resources and read job logs",
		Rules: []Rule{{Resources: []string{"*"}, Verbs: []string{"view"}}}},
	{Name: "operator", Description: "Viewer, plus create backups and restores, run and pause schedules, test notifiers",
		Rules: []Rule{
			{Resources: []string{"*"}, Verbs: []string{"view"}},
			{Resources: []string{"backups", "restores", "secrets"}, Verbs: []string{"create"}},
			{Resources: []string{"restores"}, Verbs: []string{"delete"}},
			{Resources: []string{"schedules"}, Verbs: []string{"run", "pause"}},
			{Resources: []string{"notifiers"}, Verbs: []string{"test"}},
		}},
	{Name: "admin", Description: "Everything, including deleting backups and their data",
		Rules: []Rule{{Resources: []string{"*"}, Verbs: []string{"*"}}}},
}

// Policy defines roles and maps users and groups, from any Provider, to them.
type Policy struct {
	// DefaultRole is given to every signed-in user in all namespaces ("" = none).
	DefaultRole string `json:"defaultRole,omitempty"`
	// Roles are custom roles, in addition to the built-in viewer, operator and admin.
	Roles []RoleDefinition `json:"roles,omitempty"`
	// RoleBindings grant roles to users and groups.
	RoleBindings []RoleBinding `json:"roleBindings,omitempty"`
}

// RoleDefinition is a named set of permissions.
type RoleDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Rules       []Rule `json:"rules"`
}

// Rule allows Verbs on Resources. "*" matches every resource or verb; a verb only applies to the resources
// that support it.
type Rule struct {
	Resources []string `json:"resources"`
	Verbs     []string `json:"verbs"`
}

// RoleBinding grants Role to the listed users and groups.
type RoleBinding struct {
	Role string `json:"role"`
	// Users match the username claim (email by default).
	Users []string `json:"users,omitempty"`
	// Groups match the groups claim.
	Groups []string `json:"groups,omitempty"`
	// Namespaces limits the binding to these namespaces; "*" wildcards are allowed. Empty = all namespaces.
	Namespaces []string `json:"namespaces,omitempty"`
}

// LoadPolicy reads a YAML or JSON policy file.
func LoadPolicy(file string) (*Policy, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	p := &Policy{}
	if err := yaml.UnmarshalStrict(raw, p); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", file, err)
	}
	return p, p.Validate()
}

// Validate checks role definitions, role references and namespace patterns.
func (p *Policy) Validate() error {
	seen := map[string]bool{}
	for i, rd := range p.Roles {
		switch {
		case rd.Name == "":
			return fmt.Errorf("roles[%d]: name is required", i)
		case slices.ContainsFunc(builtinRoles, func(b RoleDefinition) bool { return b.Name == rd.Name }):
			return fmt.Errorf("roles[%d]: %q is a built-in role", i, rd.Name)
		case seen[rd.Name]:
			return fmt.Errorf("roles[%d]: %q is defined twice", i, rd.Name)
		}
		seen[rd.Name] = true
		if len(rd.Rules) == 0 {
			return fmt.Errorf("role %s: needs at least one rule", rd.Name)
		}
		for j, r := range rd.Rules {
			if err := r.validate(); err != nil {
				return fmt.Errorf("role %s: rules[%d]: %w", rd.Name, j, err)
			}
		}
	}
	if p.DefaultRole != "" && p.role(p.DefaultRole) == nil {
		return fmt.Errorf("defaultRole: unknown role %q", p.DefaultRole)
	}
	for i, b := range p.RoleBindings {
		if p.role(b.Role) == nil {
			return fmt.Errorf("roleBindings[%d]: unknown role %q", i, b.Role)
		}
		if len(b.Users) == 0 && len(b.Groups) == 0 {
			return fmt.Errorf("roleBindings[%d]: needs users or groups", i)
		}
		for _, ns := range b.Namespaces {
			if _, err := path.Match(ns, ""); err != nil {
				return fmt.Errorf("roleBindings[%d]: bad namespace pattern %q", i, ns)
			}
		}
	}
	return nil
}

func (r Rule) validate() error {
	if len(r.Resources) == 0 || len(r.Verbs) == 0 {
		return fmt.Errorf("needs resources and verbs")
	}
	for _, res := range r.Resources {
		if res != "*" && resourceVerbs[res] == nil {
			return fmt.Errorf("unknown resource %q (want %s or *)", res, strings.Join(sortedKeys(resourceVerbs), ", "))
		}
	}
	for _, v := range r.Verbs {
		if v == "*" {
			continue
		}
		// Each verb must apply to at least one of the rule's resources, to catch typos like backups:pause.
		ok := false
		for _, res := range r.Resources {
			if res == "*" {
				for _, verbs := range resourceVerbs {
					ok = ok || slices.Contains(verbs, v)
				}
			} else {
				ok = ok || slices.Contains(resourceVerbs[res], v)
			}
		}
		if !ok {
			return fmt.Errorf("verb %q does not apply to %s", v, strings.Join(r.Resources, ", "))
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// role finds a built-in or custom role by name. It works on a nil Policy (built-in roles only).
func (p *Policy) role(name string) *RoleDefinition {
	for i := range builtinRoles {
		if builtinRoles[i].Name == name {
			return &builtinRoles[i]
		}
	}
	if p != nil {
		for i := range p.Roles {
			if p.Roles[i].Name == name {
				return &p.Roles[i]
			}
		}
	}
	return nil
}

// permissions expands a role's rules into sorted "resource:verb" pairs.
func (rd *RoleDefinition) permissions() []string {
	set := map[string]bool{}
	for _, r := range rd.Rules {
		for res, verbs := range resourceVerbs {
			if !slices.Contains(r.Resources, "*") && !slices.Contains(r.Resources, res) {
				continue
			}
			for _, v := range verbs {
				if slices.Contains(r.Verbs, "*") || slices.Contains(r.Verbs, v) {
					set[res+":"+v] = true
				}
			}
		}
	}
	return sortedKeys(set)
}

// Grant gives the permissions of Role in some namespaces (all when Namespaces is empty).
type Grant struct {
	Role        string   `json:"role"`
	Namespaces  []string `json:"namespaces,omitempty"`
	Permissions []string `json:"permissions"`
}

// Access is everything a user is granted.
type Access []Grant

// Grant returns the grant of a role in some namespaces; ok is false for an unknown role.
func (p *Policy) Grant(role string, namespaces []string) (Grant, bool) {
	rd := p.role(role)
	if rd == nil {
		return Grant{}, false
	}
	return Grant{Role: rd.Name, Namespaces: namespaces, Permissions: rd.permissions()}, true
}

// Access returns the grants of a user: the roles the provider granted, defaultRole and the matching role
// bindings. It works on a nil Policy (provider roles only).
func (p *Policy) Access(id *Identity) Access {
	var a Access
	for _, r := range id.Roles {
		if g, ok := p.Grant(r, nil); ok {
			a = append(a, g)
		}
	}
	if p == nil {
		return a
	}
	if g, ok := p.Grant(p.DefaultRole, nil); ok {
		a = append(a, g)
	}
	for _, b := range p.RoleBindings {
		if slices.Contains(b.Users, id.Name) || slices.ContainsFunc(b.Groups, func(g string) bool { return slices.Contains(id.Groups, g) }) {
			if g, ok := p.Grant(b.Role, b.Namespaces); ok {
				a = append(a, g)
			}
		}
	}
	return a
}

// UsesGroup reports whether any binding refers to group g.
func (p *Policy) UsesGroup(g string) bool {
	return p != nil && slices.ContainsFunc(p.RoleBindings, func(b RoleBinding) bool { return slices.Contains(b.Groups, g) })
}

// Allowed reports whether perm ("resource:verb") is granted in namespace ns. With ns == "" only grants for all
// namespaces count.
func (a Access) Allowed(ns, perm string) bool {
	return slices.ContainsFunc(a, func(g Grant) bool { return g.matches(ns) && slices.Contains(g.Permissions, perm) })
}

func (g Grant) matches(ns string) bool {
	if len(g.Namespaces) == 0 {
		return true
	}
	return ns != "" && slices.ContainsFunc(g.Namespaces, func(p string) bool {
		ok, _ := path.Match(p, ns)
		return ok
	})
}

// ViewOnly drops every permission except viewing.
func (a Access) ViewOnly() Access {
	out := make(Access, 0, len(a))
	for _, g := range a {
		g.Permissions = slices.DeleteFunc(slices.Clone(g.Permissions), func(p string) bool { return !strings.HasSuffix(p, ":view") })
		out = append(out, g)
	}
	return out
}
