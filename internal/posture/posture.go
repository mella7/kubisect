// Package posture compares how well two configs protect the cluster they run in.
//
// Making an error go away is easy when security does not count: remove the read-only
// filesystem, run as root, grant everything. This package is what tells such a fix from a
// good one.
package posture

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mella7/kubisect/internal/manifest"
)

// Weaker lists in which ways after protects less than before. It is empty when after is at
// least as strict.
func Weaker(before, after *manifest.Set) []string {
	var weaker []string
	was, is := read(before), read(after)
	for _, protection := range was.protections {
		if !is.has(protection.id) && is.covers(protection.object) {
			weaker = append(weaker, protection.lost)
		}
	}
	for _, risk := range is.risks {
		if !was.takes(risk.id) {
			weaker = append(weaker, risk.text)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(was.podSecurity)) {
		level := was.podSecurity[name]
		if now := is.podSecurity[name]; rank(now) < rank(level) {
			if now == "" {
				now = "nothing"
			}
			weaker = append(weaker, fmt.Sprintf("Namespace/%s: pod security goes from %s to %s", name, level, now))
		}
	}
	return weaker
}

// Allowed refuses changes that no suggested fix may make, whatever they repair.
func Allowed(before, after *manifest.Set) error {
	was := read(before)
	for _, risk := range read(after).risks {
		if risk.never && !was.takes(risk.id) {
			return errors.New(risk.text)
		}
	}
	return nil
}

func rank(level string) int {
	return slices.Index([]string{"", "privileged", "baseline", "restricted"}, level)
}

type protection struct {
	id     string
	object manifest.Key // the protection is only lost while this is still there
	lost   string       // what to say when it is
}

type risk struct {
	id, text string
	never    bool // not acceptable as a fix
}

type reading struct {
	objects     map[manifest.Key]bool
	protections []protection
	risks       []risk
	podSecurity map[string]string
}

func (r reading) has(id string) bool {
	return slices.ContainsFunc(r.protections, func(p protection) bool { return p.id == id })
}

func (r reading) takes(id string) bool {
	return slices.ContainsFunc(r.risks, func(k risk) bool { return k.id == id })
}

// covers tells whether a lost protection matters: a container that is gone needs none. A
// NetworkPolicy protects by being there.
func (r reading) covers(object manifest.Key) bool {
	return object.Kind == "NetworkPolicy" || r.objects[object]
}

func read(set *manifest.Set) reading {
	r := reading{objects: map[manifest.Key]bool{}, podSecurity: map[string]string{}}
	for _, o := range set.Objects {
		r.objects[o.Key] = true
		switch o.Key.Kind {
		case "NetworkPolicy":
			r.protections = append(r.protections, protection{"network policy " + o.Key.Name, o.Key, o.Key.String() + " is gone"})
		case "Namespace":
			if level := manifest.Text(o.Body, "metadata", "labels", "pod-security.kubernetes.io/enforce"); level != "" {
				r.podSecurity[o.Key.Name] = level
			}
		case "Role", "ClusterRole":
			r.readRules(o)
		case "RoleBinding", "ClusterRoleBinding":
			if manifest.Text(o.Body, "roleRef", "name") == "cluster-admin" {
				r.add(o, "cluster-admin", "gives away cluster-admin", true)
			}
		}
		if pod := o.PodSpec(); pod != nil {
			r.readPod(o, pod)
		}
	}
	return r
}

func (r *reading) add(o manifest.Object, id, text string, never bool) {
	r.risks = append(r.risks, risk{o.Key.String() + " " + id, o.Key.String() + ": " + text, never})
}

func (r *reading) readRules(o manifest.Object) {
	for _, rule := range manifest.Maps(o.Body, "rules") {
		groups, _ := rule["apiGroups"].([]any)
		resources, _ := rule["resources"].([]any)
		verbs, _ := rule["verbs"].([]any)
		for _, group := range groups {
			for _, resource := range resources {
				for _, verb := range verbs {
					id := fmt.Sprintf("%v %v/%v", verb, group, resource)
					r.add(o, id, fmt.Sprintf("may also %v %v", verb, resource), verb == "*" || resource == "*")
				}
			}
		}
	}
}

func (r *reading) readPod(o manifest.Object, pod map[string]any) {
	for _, field := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if pod[field] == true {
			r.add(o, field, "pods use "+field, true)
		}
	}
	for _, volume := range manifest.Maps(pod, "volumes") {
		if path := manifest.Text(volume, "hostPath", "path"); path != "" {
			r.add(o, "hostPath "+path, "pods mount "+path+" from the node", true)
		}
	}
	for _, c := range manifest.Containers(pod) {
		r.readContainer(o, pod, c)
	}
}

func (r *reading) readContainer(o manifest.Object, pod, c map[string]any) {
	name := manifest.Text(c, "name")
	protect := func(on bool, id, lost string) {
		if on {
			id = o.Key.String() + " " + name + " " + id
			r.protections = append(r.protections, protection{id, o.Key, fmt.Sprintf("%s: container %s %s", o.Key, name, lost)})
		}
	}
	take := func(id, text string, never bool) {
		r.add(o, name+" "+id, "container "+name+" "+text, never)
	}

	own, shared := manifest.Map(c, "securityContext"), manifest.Map(pod, "securityContext")
	effective := func(field string) any { // the container's setting wins over the pod's
		if value, set := own[field]; set {
			return value
		}
		return shared[field]
	}

	protect(own["readOnlyRootFilesystem"] == true, "read-only", "can write to its whole filesystem")
	user, hasUser := effective("runAsUser").(int64)
	protect(effective("runAsNonRoot") == true || hasUser && user != 0, "not root", "may run as root")
	protect(own["allowPrivilegeEscalation"] == false, "no escalation", "may gain privileges")
	protect(manifest.Text(c, "resources", "limits", "memory") != "", "memory limit", "has no memory limit")

	dropped, _ := manifest.At(own, "capabilities", "drop").([]any)
	protect(slices.ContainsFunc(dropped, func(c any) bool { return strings.EqualFold(fmt.Sprint(c), "ALL") }), "capabilities", "keeps its default capabilities")
	added, _ := manifest.At(own, "capabilities", "add").([]any)
	for _, capability := range added {
		harmless := capability == "NET_BIND_SERVICE" || capability == "CHOWN"
		take(fmt.Sprintf("capability %v", capability), fmt.Sprintf("gets the capability %v", capability), !harmless)
	}

	profile := manifest.Text(effective("seccompProfile"), "type")
	protect(profile == "RuntimeDefault" || profile == "Localhost", "seccomp", "runs without a seccomp profile")
	if profile == "Unconfined" {
		take("unconfined", "runs with seccomp turned off", true)
	}
	if own["privileged"] == true {
		take("privileged", "is privileged", true)
	}
	if hasUser && user == 0 {
		take("root", "runs as root", false)
	}
}
