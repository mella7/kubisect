package delta

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/manifest"
)

func TestMergeCombinesTwoRepairs(t *testing.T) {
	base := parse(t, deployment("      containers: [{name: web, image: a, env: [{name: A, value: '1'}]}, {name: side, image: s}]"))
	ours := parse(t, deployment("      containers: [{name: web, image: a, env: [{name: A, value: '1'}, {name: B, value: '2'}]}, {name: side, image: s}]"))
	theirs := parse(t, deployment("      volumes: [{name: tmp, emptyDir: {}}]\n      containers: [{name: web, image: b, env: [{name: A, value: '9'}]}, {name: side, image: s}]")+
		"\n---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: new}}")
	want := parse(t, deployment("      volumes: [{name: tmp, emptyDir: {}}]\n      containers: [{name: web, image: b, env: [{name: A, value: '9'}, {name: B, value: '2'}]}, {name: side, image: s}]")+
		"\n---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: new}}")
	if got := Merge(base, ours, theirs); !reflect.DeepEqual(got.Objects, want.Objects) {
		t.Errorf("merged:\n got %v\nwant %v", got.Objects, want.Objects)
	}
}

func TestMergeKeepsRemovals(t *testing.T) {
	base := parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {x: '1', y: '2', z: '3'}}\n---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: b}}")
	ours := parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {y: '2', z: '3'}}\n---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: b}}")
	theirs := parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {x: '1', y: '2'}}")
	want := parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {y: '2'}}")
	if got := Merge(base, ours, theirs); !reflect.DeepEqual(got.Objects, want.Objects) {
		t.Errorf("merged:\n got %v\nwant %v", got.Objects, want.Objects)
	}
}

// Two sets of changes that do not touch each other can be applied in one go or merged, the
// result is the same.
func TestMergeEqualsApplyingBoth(t *testing.T) {
	// Lists without names and embedded files cannot be merged item by item.
	simple := strings.ReplaceAll(shop, "        args: [serve, --port=80, --verbose, --cache]\n", "")
	simple = strings.ReplaceAll(simple, ", capabilities: {drop: [ALL], add: [NET_ADMIN]}", "")
	simple = strings.ReplaceAll(simple, `"a=1\nb=2\nc=3\nd=4\ne=5\nf=6\ng=7\n"`, "plain")
	simple, _, _ = strings.Cut(simple, "---\napiVersion: rbac")

	merged := 0
	for seed := range int64(300) {
		rng := rand.New(rand.NewSource(seed))
		good, bad := parse(t, simple), parse(t, simple)
		for i := range bad.Objects {
			bad.Objects[i].Body = mutate(rng, bad.Objects[i].Body).(map[string]any)
		}
		c := Compare(good, bad)
		var first, second, both []string
		reordered := false
		for _, change := range c.Changes() {
			reordered = reordered || change.Op == Reorder
			if rng.Intn(2) == 0 {
				first = append(first, change.ID)
			} else {
				second = append(second, change.ID)
			}
			both = append(both, change.ID)
		}
		if reordered || len(first) == 0 || len(second) == 0 {
			continue
		}
		merged++
		got, want := Merge(c.With(), c.With(first...), c.With(second...)), c.With(both...)
		if !reflect.DeepEqual(sorted(got), sorted(want)) {
			t.Fatalf("seed %d:\n got %v\nwant %v", seed, got.Objects, want.Objects)
		}
	}
	if merged < 100 {
		t.Errorf("only %d merges were tested", merged)
	}
}

// sorted compares named lists without their order: two inserts at the same place have none.
func sorted(set *manifest.Set) map[manifest.Key]any {
	var walk func(any) any
	walk = func(node any) any {
		switch node := node.(type) {
		case map[string]any:
			out := map[string]any{}
			for field, value := range node {
				out[field] = walk(value)
			}
			return out
		case []any:
			if names, ok := namesBy([]string{"name"}, node); ok && len(node) > 0 {
				out := map[string]any{}
				for i, name := range names {
					out[name] = walk(node[i])
				}
				return out
			}
		}
		return node
	}
	all := map[manifest.Key]any{}
	for _, o := range set.Objects {
		all[o.Key] = walk(o.Body)
	}
	return all
}
