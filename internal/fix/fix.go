// Package fix suggests repairs for a failure whose cause is known.
//
// A suggestion is only that. The caller tries each one in the sandbox, and a rule that guesses
// wrong costs one experiment. What the rules have to get right is to suggest the repair that
// keeps the intent of the change, next to the easy way out of taking the change back.
package fix

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/verdict"
)

// Case is one cause and what is known about it.
type Case struct {
	// Bad is the bad config. When there are several causes, the others are already repaired.
	Bad     *manifest.Set
	Cause   []delta.Change
	Symptom verdict.Failure
	// Without returns Bad with one change of the cause taken back.
	Without func(id string) *manifest.Set
}

// Candidate is a suggestion that has not been tried.
type Candidate struct {
	// Title says what to do.
	Title string
	// Config is the bad config with the suggestion applied.
	Config *manifest.Set
	// Undo is set when the suggestion takes the change back.
	Undo bool
	// Improve gets the failure that is left and returns a better suggestion, or nil. Programs
	// complain about one missing thing at a time.
	Improve func(verdict.Failure) *Candidate
}

// Tried is a suggestion with the outcome of its experiment.
type Tried struct {
	Candidate
	Works bool
	// Failure is what still went wrong.
	Failure *verdict.Failure
	// Refused says why the suggestion was not even tried.
	Refused error
	// Weaker lists what the suggestion gives up in security, compared to the bad config.
	Weaker []string
	// Lines is how many lines of the manifests change.
	Lines int
}

// Propose returns all suggestions for a cause, repairs first.
func Propose(c Case) []Candidate {
	var all []Candidate
	for _, rule := range []func(Case) []Candidate{
		writableFolder, moreMemory, otherProbePort, startupProbe, closestName, otherFile,
		permission, otherUser, podSecurity, serviceTarget, dns,
	} {
		all = append(all, rule(c)...)
	}
	for _, change := range c.Cause {
		all = append(all, Candidate{Title: undoTitle(change, c.Symptom), Config: c.Without(change.ID), Undo: true})
	}
	return all
}

// Rank sorts by what matters: it works, it gives up no security, it changes little.
func Rank(all []Tried) {
	order := func(k Tried) int {
		switch {
		case k.Refused != nil:
			return 2
		case !k.Works:
			return 1
		}
		return 0
	}
	slices.SortStableFunc(all, func(a, b Tried) int {
		return cmp.Or(
			cmp.Compare(order(a), order(b)),
			cmp.Compare(len(a.Weaker), len(b.Weaker)),
			cmp.Compare(a.Lines, b.Lines),
		)
	})
}

func undoTitle(c delta.Change, symptom verdict.Failure) string {
	object := c.Object.String()
	if len(c.Path) == 0 {
		if c.Op == delta.Add {
			return "Leave out " + object
		}
		return "Bring back " + object
	}
	place := c.Path.Short()
	if object != symptom.Workload {
		place = object + " " + place
	}
	switch c.Op {
	case delta.Add:
		return "Remove " + place
	case delta.Reorder:
		return "Put " + place + " back in order"
	case delta.Replace:
		old := fmt.Sprint(c.Old)
		_, isMap := c.Old.(map[string]any)
		_, isList := c.Old.([]any)
		isSecret := c.Object.Kind == "Secret" || redact.Sensitive(c.Path.Item("env"))
		if !isMap && !isList && !isSecret && len(old) <= 60 && !strings.Contains(old, "\n") {
			return "Set " + place + " back to " + old
		}
	}
	return "Put " + place + " back"
}

// edit returns a copy of the bad config with the failing container changed. Without a
// container in the symptom, it changes all containers of the workload.
func (c Case) edit(change func(pod, container map[string]any)) *manifest.Set {
	config := c.Bad.Clone()
	for _, o := range config.Objects {
		if o.Key.String() != c.Symptom.Workload {
			continue
		}
		pod := o.PodSpec()
		for _, container := range manifest.Containers(pod) {
			if c.Symptom.Container == "" || manifest.Text(container, "name") == c.Symptom.Container {
				change(pod, container)
			}
		}
	}
	return config
}

// container returns the failing container, to look at.
func (c Case) container() map[string]any {
	var found map[string]any
	c.edit(func(_, container map[string]any) { found = container })
	return found
}

// touches tells whether the cause goes through one of these fields.
func (c Case) touches(fields ...string) bool {
	return slices.ContainsFunc(c.Cause, func(change delta.Change) bool {
		return slices.ContainsFunc(fields, change.Path.Has)
	})
}

// child returns the map in a field and makes it when it is not there.
func child(parent map[string]any, field string) map[string]any {
	m, ok := parent[field].(map[string]any)
	if !ok {
		m = map[string]any{}
		parent[field] = m
	}
	return m
}

func list(parent map[string]any, field string) []any {
	l, _ := parent[field].([]any)
	return l
}

// enumerate writes "a", "a and b" or "a, b and c".
func enumerate(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}
