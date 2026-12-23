// Package suspect guesses which change causes a failure, from what the failure says.
//
// The guess only decides what is tried first. A wrong one costs time and nothing else, so the
// rules here can be rough.
package suspect

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/verdict"
)

// Weight returns how suspicious a change is. Only the relation between weights matters.
func Weight(c delta.Change, f verdict.Failure) float64 {
	weight := byField(c)
	if factor := byClass(c, f.Class); factor > 0 {
		weight *= factor
	}
	evidence := strings.ToLower(f.Message + "\n" + strings.Join(verdict.Telling(f.Log), "\n"))
	for _, hint := range hints {
		if hint.says.MatchString(evidence) && hint.about(c) {
			weight *= hint.factor
		}
	}
	if mentions(evidence, c, place(c)) {
		weight *= 20
	}
	if mentions(evidence, c, changedWords(c)) {
		weight *= 20
	}
	if c.Object.String() == f.Workload {
		weight *= 2
	}
	return weight
}

// byField is how often this kind of field breaks an app, without looking at the failure.
func byField(c delta.Change) float64 {
	switch p := c.Path; {
	case p.Has("labels") || p.Has("annotations"):
		return 0.1
	case p.EndsWith("image") || p.Has("securityContext") || p.Has("command") || p.Has("args"):
		return 3
	case p.Has("env") || p.Has("envFrom") || p.Has("volumeMounts") || p.Has("volumes"),
		p.Has("livenessProbe") || p.Has("readinessProbe") || p.Has("startupProbe"),
		is(c, "ConfigMap", "Secret"):
		return 2
	}
	return 1
}

// byClass raises the fields that this kind of failure usually comes from.
func byClass(c delta.Change, class verdict.Class) float64 {
	p := c.Path
	when := func(suspicious bool, factor float64) float64 {
		if suspicious {
			return factor
		}
		return 0
	}
	switch class {
	case verdict.OutOfMemory:
		return max(when(p.EndsWith("limits", "memory") || p.EndsWith("resources") || p.EndsWith("limits") || is(c, "LimitRange"), 50),
			when(p.Has("env") || p.Has("args") || is(c, "ConfigMap"), 2))
	case verdict.Config, verdict.Volume:
		return max(when(p.Has("secretKeyRef") || p.Has("configMapKeyRef") || p.Has("envFrom") || p.Has("volumes"), 10),
			when(p.Has("env") || is(c, "Secret", "ConfigMap", "PersistentVolumeClaim"), 5))
	case verdict.Image:
		return when(p.EndsWith("image") || p.Has("imagePullSecrets"), 100)
	case verdict.Start:
		return when(p.Has("command") || p.Has("args") || p.Has("workingDir") || p.Has("securityContext"), 10)
	case verdict.Startup:
		return max(when(p.Has("startupProbe"), 30), when(p.Has("ports") || p.Has("env"), 3))
	case verdict.Liveness:
		return max(when(p.Has("livenessProbe") || p.Has("startupProbe"), 30), when(p.Has("ports") || p.Has("env"), 3))
	case verdict.Readiness:
		return max(when(p.Has("readinessProbe"), 30), when(p.Has("ports") || p.Has("env"), 3))
	case verdict.Unreachable:
		return max(when(is(c, "Service"), 20), when(p.Has("labels") && p.Has("template"), 100), when(p.Has("ports"), 5))
	case verdict.Blocked:
		return max(when(p.Has("securityContext") || p.Has("serviceAccountName"), 10), when(is(c, "ResourceQuota", "LimitRange", "ServiceAccount"), 10), when(is(c, "Namespace"), 200))
	case verdict.Check:
		return when(is(c, "Service", "NetworkPolicy", "Ingress"), 5)
	}
	return 0
}

// hints connect phrases in messages and logs to the settings behind them.
var hints = []struct {
	says   *regexp.Regexp
	about  func(delta.Change) bool
	factor float64
}{
	{regexp.MustCompile(`read-only file ?system|erofs`), func(c delta.Change) bool { return c.Path.Has("readOnlyRootFilesystem") }, 100},
	{regexp.MustCompile(`read-only file ?system|erofs`), func(c delta.Change) bool { return c.Path.Has("volumeMounts") || c.Path.EndsWith("securityContext") }, 10},
	{regexp.MustCompile(`permission denied|not permitted|eacces|eperm|run as root|runasnonroot`), func(c delta.Change) bool { return c.Path.Has("securityContext") }, 20},
	{regexp.MustCompile(`forbidden|unauthorized|cannot (get|list|watch|create|update|patch|delete) resource`), func(c delta.Change) bool {
		return is(c, "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding", "ServiceAccount") || c.Path.Has("serviceAccountName") || c.Path.Has("automountServiceAccountToken")
	}, 50},
	{regexp.MustCompile(`connection refused|no such host|timed? ?out|unreachable|name resolution|dial tcp`), func(c delta.Change) bool {
		return is(c, "NetworkPolicy", "Service") || c.Path.Has("env") || c.Path.Has("ports")
	}, 5},
	{regexp.MustCompile(`unknown (flag|option|argument)|unrecognized|usage:`), func(c delta.Change) bool { return c.Path.Has("args") || c.Path.Has("command") }, 20},
}

func is(c delta.Change, kinds ...string) bool {
	for _, kind := range kinds {
		if c.Object.Kind == kind {
			return true
		}
	}
	return false
}

// mentions tells whether the evidence has one of these names in it.
func mentions(evidence string, c delta.Change, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		name = strings.ToLower(name)
		// The container's own name is in many messages. Short words are in all of them.
		return len(name) >= 4 && name != strings.ToLower(c.Path.Container()) && strings.Contains(evidence, name)
	})
}

// place names where the change is: the environment variable, the key, the file.
func place(c delta.Change) []string {
	var names []string
	for _, step := range c.Path {
		names = append(names, step.Item)
	}
	if fields := c.Path.Fields(); len(fields) > 0 && is(c, "ConfigMap", "Secret") {
		names = append(names, fields[len(fields)-1])
	}
	return names
}

// changedWords returns what is only in one of the two values: a port, a host, a path.
func changedWords(c delta.Change) []string {
	was, is := words(c.Old), words(c.New)
	return slices.DeleteFunc(slices.Concat(was, is), func(word string) bool {
		return slices.Contains(was, word) && slices.Contains(is, word)
	})
}

// words cuts a plain value where a log might, so that parts of an address count on their own.
func words(value any) []string {
	switch value.(type) {
	case string, int64:
	default:
		return nil
	}
	text := fmt.Sprint(value)
	return append(strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_-.", r)
	}), strings.TrimSpace(text))
}
