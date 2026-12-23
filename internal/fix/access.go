package fix

import (
	"fmt"
	"regexp"
	"slices"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

const rbacGroup = "rbac.authorization.k8s.io"

var forbidden = regexp.MustCompile(`User "system:serviceaccount:([^:"]+):([^"]+)" cannot (\w+) resource "([^"]+)" in API group "([^"]*)" in the namespace "([^"]+)"`)

// grant is one thing a service account was not allowed to do.
type grant struct{ namespace, account, verb, resource, group, target string }

func missingGrant(f verdict.Failure) (grant, bool) {
	for _, line := range slices.Backward(append([]string{f.Message}, f.Log...)) {
		if m := forbidden.FindStringSubmatch(line); m != nil {
			return grant{m[1], m[2], m[3], m[4], m[5], m[6]}, true
		}
	}
	return grant{}, false
}

// permission grants exactly what the API server refused, one verb on one resource at a time.
// Permissions for the whole cluster are left to a person.
func permission(c Case) []Candidate {
	missing, ok := missingGrant(c.Symptom)
	if !ok {
		return nil
	}
	return []Candidate{c.withGrants([]grant{missing})}
}

func (c Case) withGrants(grants []grant) Candidate {
	config := c.Bad.Clone()
	verbs := map[string][]string{}
	var resources, parts []string
	for _, g := range grants {
		allow(config, g)
		if !slices.Contains(resources, g.resource) {
			resources = append(resources, g.resource)
		}
		verbs[g.resource] = append(verbs[g.resource], g.verb)
	}
	for _, resource := range resources {
		parts = append(parts, enumerate(verbs[resource])+" "+resource)
	}
	return Candidate{
		Title:  fmt.Sprintf("Allow ServiceAccount %s to %s", grants[0].account, enumerate(parts)),
		Config: config,
		Improve: func(left verdict.Failure) *Candidate {
			next, ok := missingGrant(left)
			if !ok || slices.Contains(grants, next) || next.account != grants[0].account || len(grants) >= 8 {
				return nil
			}
			better := c.withGrants(append(slices.Clone(grants), next))
			return &better
		},
	}
}

// allow adds a permission to the Role the account already has, or gives it a new one.
func allow(config *manifest.Set, g grant) {
	for _, o := range config.Objects {
		if o.Key.Kind != "RoleBinding" || o.Key.Namespace != g.target || manifest.Text(o.Body, "roleRef", "kind") != "Role" {
			continue
		}
		mine := slices.ContainsFunc(manifest.Maps(o.Body, "subjects"), func(s map[string]any) bool {
			return s["kind"] == "ServiceAccount" && s["name"] == g.account && (s["namespace"] == nil || s["namespace"] == g.namespace)
		})
		role, exists := config.Get(manifest.Key{Group: rbacGroup, Kind: "Role", Namespace: g.target, Name: manifest.Text(o.Body, "roleRef", "name")})
		if mine && exists {
			addRule(role.Body, g)
			return
		}
	}
	name := g.account + "-" + g.resource
	metadata := func() map[string]any { return map[string]any{"name": name, "namespace": g.target} }
	role := map[string]any{"apiVersion": rbacGroup + "/v1", "kind": "Role", "metadata": metadata()}
	addRule(role, g)
	config.Put(manifest.Object{Key: manifest.Key{Group: rbacGroup, Kind: "Role", Namespace: g.target, Name: name}, Body: role})
	config.Put(manifest.Object{
		Key: manifest.Key{Group: rbacGroup, Kind: "RoleBinding", Namespace: g.target, Name: name},
		Body: map[string]any{
			"apiVersion": rbacGroup + "/v1",
			"kind":       "RoleBinding",
			"metadata":   metadata(),
			"roleRef":    map[string]any{"apiGroup": rbacGroup, "kind": "Role", "name": name},
			"subjects":   []any{map[string]any{"kind": "ServiceAccount", "name": g.account, "namespace": g.namespace}},
		},
	})
}

func addRule(role map[string]any, g grant) {
	for _, rule := range manifest.Maps(role, "rules") {
		groups, resources := list(rule, "apiGroups"), list(rule, "resources")
		if len(groups) == 1 && groups[0] == g.group && len(resources) == 1 && resources[0] == g.resource && rule["resourceNames"] == nil {
			rule["verbs"] = append(list(rule, "verbs"), g.verb)
			return
		}
	}
	role["rules"] = append(list(role, "rules"), map[string]any{
		"apiGroups": []any{g.group}, "resources": []any{g.resource}, "verbs": []any{g.verb},
	})
}

// noName matches how resolvers say that they cannot find a name.
var noName = regexp.MustCompile(`(?i)no such host|name resolution|bad address|could ?n[o']t resolve|EAI_AGAIN|ENOTFOUND|` +
	`name or service not known|name does not resolve|\[Errno -[23]\]|UnknownHost|lookup \S+ on \S+:53`)

// dns opens the way to the name server in a NetworkPolicy that forgot about it.
func dns(c Case) []Candidate {
	lost := noName.MatchString(c.Symptom.Message) || slices.ContainsFunc(c.Symptom.Log, noName.MatchString)
	if !lost {
		return nil
	}
	var all []Candidate
	seen := map[manifest.Key]bool{}
	for _, change := range c.Cause {
		if change.Object.Kind != "NetworkPolicy" || change.Op == delta.Remove && len(change.Path) == 0 || seen[change.Object] {
			continue
		}
		seen[change.Object] = true
		config := c.Bad.Clone()
		policy, ok := config.Get(change.Object)
		if !ok {
			continue
		}
		spec := child(policy.Body, "spec")
		port := func(protocol string) any { return map[string]any{"port": int64(53), "protocol": protocol} }
		spec["egress"] = append(list(spec, "egress"), map[string]any{
			"to":    []any{map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "kube-system"}}}},
			"ports": []any{port("UDP"), port("TCP")},
		})
		all = append(all, Candidate{Title: "Let the pods behind " + change.Object.String() + " reach the cluster's DNS", Config: config})
	}
	return all
}
