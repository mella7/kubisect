// Package e2e checks the examples, and with the tag e2e it also solves them in a real cluster.
package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/yaml"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/lab"
	"github.com/mella7/kubisect/internal/manifest"
)

// example is a broken app and what kubisect should say about it.
type example struct {
	name      string
	good, bad *manifest.Set

	Good, Bad string // file names, when they are not good.yaml and bad.yaml
	Check     string // for --check
	// Causes lists the changes of every cause, the way a report writes them.
	Causes [][]string
	// Fixes holds the title of the best fix for every cause.
	Fixes []string
}

func examples(t *testing.T) []example {
	t.Helper()
	files, err := filepath.Glob("../../examples/*/expect.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	var all []example
	for _, file := range files {
		folder := filepath.Dir(file)
		e := example{name: filepath.Base(folder), Good: "good.yaml", Bad: "bad.yaml"}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(text, &e); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if e.good, e.bad, err = lab.Load(filepath.Join(folder, e.Good), filepath.Join(folder, e.Bad), nil, nil); err != nil {
			t.Fatalf("%s: %v", e.name, err)
		}
		all = append(all, e)
	}
	return all
}

// place writes where a change is, like a report does. Changes to the only workload can leave
// its name out.
func place(c delta.Change) string { return strings.TrimSpace(c.Object.String() + " " + c.Path.Short()) }

func matches(c delta.Change, want string) bool {
	return place(c) == want || c.Path.Short() == want
}

func TestExamplesAreValid(t *testing.T) {
	strict := serializer.NewCodecFactory(scheme.Scheme, serializer.EnableStrict).UniversalDeserializer()
	for _, e := range examples(t) {
		for side, set := range map[string]*manifest.Set{"good": e.good, "bad": e.bad} {
			for _, o := range set.Objects {
				if _, _, err := strict.Decode([]byte(o.YAML()), nil, nil); err != nil {
					t.Errorf("%s, %s config, %s: %v", e.name, side, o.Key, err)
				}
			}
		}
		if len(e.Causes) != len(e.Fixes) {
			t.Errorf("%s: %d causes and %d fixes", e.name, len(e.Causes), len(e.Fixes))
		}
	}
}

// The expected causes must be among the differences, and must not be the only ones: finding a
// change is no achievement when there is no other.
func TestExpectedCausesExist(t *testing.T) {
	for _, e := range examples(t) {
		good, bad := e.good.Clone(), e.bad.Clone()
		manifest.Align(good, bad)
		compared := delta.Compare(good, bad)
		for { // look into every block
			var blocks []string
			for _, c := range compared.Changes() {
				if c.Splittable {
					blocks = append(blocks, c.ID)
				}
			}
			if len(blocks) == 0 {
				break
			}
			compared = compared.Split(blocks...)
		}
		changes, wanted := compared.Changes(), 0
		for _, cause := range e.Causes {
			for _, want := range cause {
				wanted++
				if !slices.ContainsFunc(changes, func(c delta.Change) bool { return matches(c, want) }) {
					t.Errorf("%s: there is no change %q", e.name, want)
				}
			}
		}
		if len(changes) <= wanted {
			t.Errorf("%s: all %d changes are causes", e.name, len(changes))
		}
	}
}
