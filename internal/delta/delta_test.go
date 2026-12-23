package delta

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/manifest"
)

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// deployment wraps a pod spec, written as YAML flow or block text indented by six spaces.
func deployment(podSpec string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n" + podSpec
}

func compare(t *testing.T, good, bad string) *Comparison {
	t.Helper()
	return Compare(parse(t, good), parse(t, bad))
}

// summary prints changes the way a person would check them.
func summary(changes []Change) []string {
	var lines []string
	for _, c := range changes {
		line := fmt.Sprintf("%s %s %s", c.Op, c.Object, c.Path.Short())
		switch c.Op {
		case Replace:
			line += fmt.Sprintf(" %v -> %v", c.Old, c.New)
		case Add:
			line += fmt.Sprintf(" %v", c.New)
		}
		lines = append(lines, line)
	}
	return lines
}

func wantChanges(t *testing.T, got []Change, want ...string) {
	t.Helper()
	if lines := summary(got); !slices.Equal(lines, want) {
		t.Errorf("changes:\n  %s\nwant:\n  %s", strings.Join(lines, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestEqualConfigsHaveNoChanges(t *testing.T) {
	text := deployment("      containers: [{name: web, image: a, ports: [{containerPort: 80}]}]")
	wantChanges(t, compare(t, text, text).Changes())
}

func TestListItemsAreMatchedByName(t *testing.T) {
	good := deployment(`
      containers:
      - name: web
        image: web:1
        env: [{name: A, value: "1"}, {name: B, value: "2"}, {name: C, value: "3"}]
      - {name: proxy, image: proxy:1}`)
	bad := deployment(`
      containers:
      - name: web
        image: web:2
        env: [{name: A, value: "1"}, {name: C, value: "9"}, {name: D, value: "4"}]
      - {name: proxy, image: proxy:1}`)
	wantChanges(t, compare(t, good, bad).Changes(),
		"remove Deployment/web containers[web].env[B]",
		"replace Deployment/web containers[web].env[C].value 3 -> 9",
		"add Deployment/web containers[web].env[D] map[name:D value:4]",
		"replace Deployment/web containers[web].image web:1 -> web:2",
	)
}

func TestMountsWithTheSameVolumeAreMatchedByPath(t *testing.T) {
	good := deployment("      containers: [{name: web, volumeMounts: [{name: d, mountPath: /a}, {name: d, mountPath: /b}]}]")
	bad := deployment("      containers: [{name: web, volumeMounts: [{name: d, mountPath: /a, readOnly: true}, {name: d, mountPath: /b}]}]")
	wantChanges(t, compare(t, good, bad).Changes(),
		"add Deployment/web containers[web].volumeMounts[/a].readOnly true")
}

func TestOnlyPortIsComparedEvenWhenItsNumberChanged(t *testing.T) {
	good := "apiVersion: v1\nkind: Service\nmetadata: {name: web}\nspec: {ports: [{port: 80, targetPort: 8080}]}"
	bad := "apiVersion: v1\nkind: Service\nmetadata: {name: web}\nspec: {ports: [{port: 81, targetPort: 8080}]}"
	wantChanges(t, compare(t, good, bad).Changes(), "replace Service/web spec.ports[80].port 80 -> 81")
}

// The more precise the path, the more useful the answer.
func TestAddedMapWithOneFieldIsNamedByThatField(t *testing.T) {
	good := deployment("      containers: [{name: web}]")
	bad := deployment("      containers: [{name: web, securityContext: {readOnlyRootFilesystem: true}}]")
	wantChanges(t, compare(t, good, bad).Changes(),
		"add Deployment/web containers[web].securityContext.readOnlyRootFilesystem true")
}

func TestAddedMapIsOneChangeUntilSplit(t *testing.T) {
	good := deployment("      containers: [{name: web}]")
	bad := deployment("      containers: [{name: web, securityContext: {readOnlyRootFilesystem: true, runAsUser: 1000}}]")
	whole := compare(t, good, bad)
	wantChanges(t, whole.Changes(),
		"add Deployment/web containers[web].securityContext map[readOnlyRootFilesystem:true runAsUser:1000]")
	if !whole.Changes()[0].Splittable {
		t.Fatal("the change cannot be split")
	}

	parts := whole.Split(whole.Changes()[0].ID)
	wantChanges(t, parts.Changes(),
		"add Deployment/web containers[web].securityContext.readOnlyRootFilesystem true",
		"add Deployment/web containers[web].securityContext.runAsUser 1000")

	built := parts.With(parts.Changes()[1].ID)
	want := parse(t, deployment("      containers: [{name: web, securityContext: {runAsUser: 1000}}]"))
	if !reflect.DeepEqual(built.Objects, want.Objects) {
		t.Errorf("built %v\nwant  %v", built.Objects, want.Objects)
	}
	if none := parts.With(); !reflect.DeepEqual(none.Objects, parse(t, good).Objects) {
		t.Errorf("an empty securityContext was left behind: %v", none.Objects)
	}
}

func TestRemovedMapSplitsToo(t *testing.T) {
	good := deployment("      containers: [{name: web, resources: {limits: {memory: 1Gi}, requests: {cpu: 1}}}]")
	bad := deployment("      containers: [{name: web}]")
	c := compare(t, good, bad)
	wantChanges(t, c.Changes(), "remove Deployment/web containers[web].resources")
	c = c.Split(c.Changes()[0].ID)
	wantChanges(t, c.Changes(),
		"remove Deployment/web containers[web].resources.limits.memory",
		"remove Deployment/web containers[web].resources.requests.cpu")
}

func TestAddedListSplitsIntoItems(t *testing.T) {
	good := deployment("      containers: [{name: web}]")
	bad := deployment("      containers: [{name: web, env: [{name: A, value: x}, {name: B, value: z}]}]")
	c := compare(t, good, bad)
	if n := len(c.Changes()); n != 1 {
		t.Fatalf("%d changes, want 1", n)
	}
	c = c.Split(c.Changes()[0].ID)
	wantChanges(t, c.Changes(),
		"add Deployment/web containers[web].env[A] map[name:A value:x]",
		"add Deployment/web containers[web].env[B] map[name:B value:z]")
}

// Half a container or half an environment variable is never valid.
func TestListItemsAreNotTakenApart(t *testing.T) {
	good := deployment("      containers: [{name: web}]")
	bad := deployment("      containers: [{name: web}, {name: side, image: x, command: [run]}]")
	changes := compare(t, good, bad).Changes()
	if len(changes) != 1 || changes[0].Splittable {
		t.Errorf("changes = %+v, want one that cannot be split", changes)
	}
}

func configMap(key, text string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cfg}\ndata:\n  " + key + ": |\n    " +
		strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n    ") + "\n"
}

func TestEmbeddedFileIsNarrowedToTheLine(t *testing.T) {
	good := configMap("nginx.conf", "user web;\nlisten 8080;\nroot /srv;\n")
	bad := configMap("nginx.conf", "user web;\nlisten 80;\nroot /srv;\n")
	changes := compare(t, good, bad).Changes()
	wantChanges(t, changes, "replace ConfigMap/cfg data[nginx.conf]:2 listen 8080;\n -> listen 80;\n")
}

func TestEmbeddedFileSplitsIntoBlocks(t *testing.T) {
	good := configMap("app.ini", "a=1\nb=2\nc=3\nd=4\ne=5\n")
	bad := configMap("app.ini", "a=1\nb=9\nc=3\nd=4\ne=5\nf=6\n")
	c := compare(t, good, bad)
	if len(c.Changes()) != 1 || !c.Changes()[0].Splittable {
		t.Fatalf("changes = %v, want one that can be split", summary(c.Changes()))
	}
	c = c.Split(c.Changes()[0].ID)
	wantChanges(t, c.Changes(),
		"replace ConfigMap/cfg data[app.ini]:2 b=2\n -> b=9\n",
		"add ConfigMap/cfg data[app.ini]:6 f=6\n")

	built := c.With(c.Changes()[1].ID)
	got := built.Objects[0].Body["data"].(map[string]any)["app.ini"]
	if want := "a=1\nb=2\nc=3\nd=4\ne=5\nf=6\n"; got != want {
		t.Errorf("built %q, want %q", got, want)
	}
}

func TestRulesWithoutNamesAreMatchedByContent(t *testing.T) {
	role := func(rules string) string {
		return "apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata: {name: web}\nrules:\n" + rules
	}
	good := role("- {apiGroups: [''], resources: [secrets], verbs: [get]}\n- {apiGroups: [''], resources: [pods], verbs: [get, list, watch]}")
	bad := role("- {apiGroups: [''], resources: [secrets], verbs: [get]}\n- {apiGroups: [''], resources: [pods], verbs: [get, watch]}")
	wantChanges(t, compare(t, good, bad).Changes(), "remove Role/web rules[1].verbs[1]")
}

func TestArgumentsAreComparedOneByOne(t *testing.T) {
	good := deployment("      containers: [{name: web, args: [--port=80, --log=debug, --x]}]")
	bad := deployment("      containers: [{name: web, args: [--port=81, --log=info, --x]}]")
	wantChanges(t, compare(t, good, bad).Changes(),
		"replace Deployment/web containers[web].args[0] --port=80 -> --port=81",
		"replace Deployment/web containers[web].args[1] --log=debug -> --log=info")
}

func TestWholeObjects(t *testing.T) {
	good := "{apiVersion: v1, kind: Service, metadata: {name: old}}\n---\n{apiVersion: v1, kind: Service, metadata: {name: same}}"
	bad := "{apiVersion: v1, kind: Service, metadata: {name: same}}\n---\n{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny}}"
	c := compare(t, good, bad)
	changes := c.Changes()
	if len(changes) != 2 || changes[0].Op != Remove || changes[0].Object.Name != "old" || changes[1].Op != Add || changes[1].Object.Kind != "NetworkPolicy" {
		t.Fatalf("changes = %v", summary(changes))
	}
	built := c.With(changes[1].ID)
	if len(built.Objects) != 3 {
		t.Errorf("good plus the policy has %d objects, want 3", len(built.Objects))
	}
}

// Init containers run in order, so a different order is a real difference.
func TestOrderIsAChangeOfItsOwn(t *testing.T) {
	good := deployment("      initContainers: [{name: a, image: x}, {name: b, image: y}, {name: c, image: z}]")
	bad := deployment("      initContainers: [{name: b, image: y}, {name: a, image: x}, {name: c, image: z2}]")
	c := compare(t, good, bad)
	var ops []Op
	for _, change := range c.Changes() {
		ops = append(ops, change.Op)
	}
	if !slices.Equal(ops, []Op{Replace, Reorder}) {
		t.Fatalf("changes = %v", summary(c.Changes()))
	}
	order := func(set *manifest.Set) string {
		spec := set.Objects[0].Body["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		var names []string
		for _, c := range spec["initContainers"].([]any) {
			names = append(names, c.(map[string]any)["name"].(string))
		}
		return strings.Join(names, "")
	}
	if got := order(c.With(c.Changes()[0].ID)); got != "abc" {
		t.Errorf("order without the reorder change = %s", got)
	}
	if got := order(c.With(c.Changes()[1].ID)); got != "bac" {
		t.Errorf("order with the reorder change = %s", got)
	}
}

func TestBuiltConfigsDoNotShareMemory(t *testing.T) {
	c := compare(t, deployment("      containers: [{name: web, image: a}]"), deployment("      containers: [{name: web, image: b}]"))
	first := c.With()
	first.Objects[0].Body["spec"].(map[string]any)["template"] = "destroyed"
	if reflect.DeepEqual(first.Objects, c.With().Objects) {
		t.Error("changing one built config changed the next one")
	}
}

// The end of a path says the most.
func TestEndOfAPathFits(t *testing.T) {
	api := Path{{Field: "spec"}, {Field: "template"}, {Field: "spec"}, {Field: "containers"}, {Item: "api"}, {Field: "securityContext"}, {Field: "readOnlyRootFilesystem"}}
	role := Path{{Field: "metadata"}, {Field: "annotations"}, {Field: "example.com/role"}}
	args := Path{{Field: "spec"}, {Field: "template"}, {Field: "spec"}, {Field: "containers"}, {Item: "a-very-long-name"}, {Field: "args"}, {Item: "4"}}
	for _, test := range []struct {
		path    Path
		letters int
		want    string
	}{
		{api, 60, "containers[api].securityContext.readOnlyRootFilesystem"},
		{api, 40, "securityContext.readOnlyRootFilesystem"},
		{api, 5, "readOnlyRootFilesystem"},
		{role, 30, "annotations[example.com/role]"},
		{role, 20, "[example.com/role]"},
		{args, 20, "args[4]"},
	} {
		if got := test.path.End(test.letters); got != test.want {
			t.Errorf("%d letters: got %s, want %s", test.letters, got, test.want)
		}
	}
}

func TestPathsAreReadable(t *testing.T) {
	path := Path{{Field: "metadata"}, {Field: "labels"}, {Field: "app.kubernetes.io/name"}}
	if got := path.String(); got != "metadata.labels[app.kubernetes.io/name]" {
		t.Errorf("path = %s", got)
	}
	cron := Path{{Field: "spec"}, {Field: "jobTemplate"}, {Field: "spec"}, {Field: "template"}, {Field: "spec"}, {Field: "containers"}, {Item: "job"}, {Field: "image"}}
	if got := cron.Short(); got != "containers[job].image" {
		t.Errorf("short path = %s", got)
	}
	if got := cron.Container(); got != "job" {
		t.Errorf("container = %q", got)
	}
	if !cron.EndsWith("containers", "image") || cron.EndsWith("containers") {
		t.Error("EndsWith does not look at the last fields only")
	}
}

const shop = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, labels: {app: web, tier: front}}
spec:
  replicas: 2
  template:
    metadata: {labels: {app: web}}
    spec:
      initContainers: [{name: one, image: a}, {name: two, image: b}, {name: three, image: c}]
      containers:
      - name: web
        image: web:1
        args: [serve, --port=80, --verbose, --cache]
        env: [{name: A, value: "1"}, {name: B, value: "2"}, {name: C, value: "3"}, {name: D, value: "4"}]
        resources: {limits: {cpu: "1", memory: 1Gi}, requests: {cpu: 100m}}
        securityContext: {runAsUser: 1000, capabilities: {drop: [ALL], add: [NET_ADMIN]}}
        volumeMounts: [{name: tmp, mountPath: /tmp}, {name: cfg, mountPath: /etc/app}]
      volumes: [{name: tmp, emptyDir: {}}, {name: cfg, configMap: {name: cfg}}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: cfg}
data:
  app.ini: "a=1\nb=2\nc=3\nd=4\ne=5\nf=6\ng=7\n"
  mode: fast
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: web}
rules:
- {apiGroups: [""], resources: [pods], verbs: [get, list, watch]}
- {apiGroups: [apps], resources: [deployments], verbs: [get]}
---
apiVersion: v1
kind: Service
metadata: {name: web}
spec: {ports: [{name: http, port: 80}], selector: {app: web}}
`

// mutate damages a tree at random: it drops, changes, adds and shuffles things.
func mutate(rng *rand.Rand, node any) any {
	switch node := node.(type) {
	case map[string]any:
		for _, field := range slices.Sorted(mapKeys(node)) {
			if field == "kind" || field == "apiVersion" || field == "metadata" || field == "name" {
				continue
			}
			switch rng.Intn(12) {
			case 0:
				delete(node, field)
			case 1:
				node["extra"+field] = map[string]any{"x": int64(1), "y": map[string]any{"z": "2"}}
			default:
				node[field] = mutate(rng, node[field])
			}
		}
	case []any:
		for i := range node {
			node[i] = mutate(rng, node[i])
		}
		switch rng.Intn(8) {
		case 0:
			rng.Shuffle(len(node), func(i, j int) { node[i], node[j] = node[j], node[i] })
		case 1:
			if len(node) > 0 {
				i := rng.Intn(len(node))
				return slices.Delete(node, i, i+1)
			}
		case 2:
			if len(node) > 0 {
				if _, isMap := node[0].(map[string]any); isMap {
					return slices.Insert(node, rng.Intn(len(node)+1), any(map[string]any{"name": fmt.Sprint("new", rng.Intn(99)), "v": "1"}))
				}
				return slices.Insert(node, rng.Intn(len(node)+1), any(fmt.Sprint("new", rng.Intn(99))))
			}
		}
	case string:
		if lines := strings.SplitAfter(node, "\n"); len(lines) > 2 {
			for i := range lines {
				if rng.Intn(4) == 0 {
					lines[i] = strings.Repeat("changed\n", rng.Intn(3))
				}
			}
			return strings.Join(lines, "")
		}
		if rng.Intn(6) == 0 {
			return node + "-changed"
		}
	case int64:
		if rng.Intn(4) == 0 {
			return node + 1
		}
	}
	return node
}

func mapKeys(m map[string]any) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func byKey(set *manifest.Set) map[manifest.Key]any {
	all := map[manifest.Key]any{}
	for _, o := range set.Objects {
		all[o.Key] = o.Body
	}
	return all
}

// The promise the search relies on: no changes give the good config, all changes give the
// bad one, at any level of detail, and the order in which changes are named does not matter.
func TestAnySubsetCanBeBuilt(t *testing.T) {
	for seed := range int64(300) {
		rng := rand.New(rand.NewSource(seed))
		good, bad := parse(t, shop), parse(t, shop)
		for i := range bad.Objects {
			bad.Objects[i].Body = mutate(rng, bad.Objects[i].Body).(map[string]any)
		}
		if rng.Intn(3) == 0 {
			bad.Objects = bad.Objects[1:]
		}

		comparison := Compare(good, bad)
		for level := 0; ; level++ {
			var all, splittable []string
			for _, change := range comparison.Changes() {
				if slices.Contains(all, change.ID) {
					t.Fatalf("seed %d level %d: two changes are called %s", seed, level, change.ID)
				}
				all = append(all, change.ID)
				if change.Splittable {
					splittable = append(splittable, change.ID)
				}
			}
			if got := byKey(comparison.With()); !reflect.DeepEqual(got, byKey(good)) {
				t.Fatalf("seed %d level %d: no changes do not give the good config\n got %v\nwant %v", seed, level, got, byKey(good))
			}
			if got := byKey(comparison.With(all...)); !reflect.DeepEqual(got, byKey(bad)) {
				t.Fatalf("seed %d level %d: all changes do not give the bad config\n got %v\nwant %v", seed, level, got, byKey(bad))
			}
			var some []string
			for _, id := range all {
				if rng.Intn(2) == 0 {
					some = append(some, id)
				}
			}
			forward := byKey(comparison.With(some...))
			slices.Reverse(some)
			if backward := byKey(comparison.With(some...)); !reflect.DeepEqual(forward, backward) {
				t.Fatalf("seed %d level %d: the order of changes matters", seed, level)
			}
			if len(splittable) == 0 {
				break
			}
			if level > 10 {
				t.Fatalf("seed %d: still splitting after %d levels", seed, level)
			}
			comparison = comparison.Split(splittable...)
		}
	}
}

func TestTheOnlyIngressRuleIsTheSameOne(t *testing.T) {
	good := parse(t, "{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web}, spec: {rules: [{host: staging.example.com, http: {}}]}}")
	bad := parse(t, "{apiVersion: networking.k8s.io/v1, kind: Ingress, metadata: {name: web}, spec: {rules: [{host: example.com, http: {}}]}}")
	changes := Compare(good, bad).Changes()
	if len(changes) != 1 || changes[0].Path.String() != "spec.rules[staging.example.com].host" {
		t.Errorf("changes = %+v", changes)
	}
}
