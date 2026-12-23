package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func parse(t *testing.T, text string) *Set {
	t.Helper()
	set, err := Parse(strings.NewReader(text), "test.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return set
}

func names(set *Set) []string {
	var all []string
	for _, o := range set.Objects {
		all = append(all, o.Key.String())
	}
	return all
}

func dig(t *testing.T, body map[string]any, path ...string) any {
	t.Helper()
	var node any = body
	for _, field := range path {
		m, ok := node.(map[string]any)
		if !ok {
			t.Fatalf("%v: %q is not inside a map", path, field)
		}
		node = m[field]
	}
	return node
}

func TestParseReadsEveryDocumentInOrder(t *testing.T) {
	set := parse(t, `
# Source: shop/templates/web.yaml
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
---
# only a comment
---
apiVersion: v1
kind: Service
metadata: {name: web}
---
`)
	want := []string{"Deployment/web", "Service/web"}
	if got := names(set); !slices.Equal(got, want) {
		t.Errorf("objects = %v, want %v", got, want)
	}
}

func TestParseFlattensLists(t *testing.T) {
	set := parse(t, `
apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: ConfigMap, metadata: {name: a}}
- {apiVersion: v1, kind: ConfigMap, metadata: {name: b}}
`)
	if got := names(set); !slices.Equal(got, []string{"ConfigMap/a", "ConfigMap/b"}) {
		t.Errorf("objects = %v", got)
	}
}

// client-go panics on plain ints and rejects ports written as floats.
func TestParseKeepsWholeNumbersAsInt64(t *testing.T) {
	set := parse(t, `{apiVersion: v1, kind: Service, metadata: {name: web}, spec: {port: 8080}}`)
	if got := dig(t, set.Objects[0].Body, "spec", "port"); got != int64(8080) {
		t.Errorf("port = %v (%T), want int64 8080", got, got)
	}
}

func TestParseErrorsSayWhere(t *testing.T) {
	for name, text := range map[string]string{
		"no kind": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\nmetadata: {name: b}\n",
		"no name": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\napiVersion: v1\nkind: ConfigMap\n",
		"syntax":  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\nkind: [\n",
	} {
		_, err := Parse(strings.NewReader(text), "prod.yaml")
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if !strings.Contains(err.Error(), "prod.yaml, document 2") {
			t.Errorf("%s: error %q does not say where", name, err)
		}
	}
}

func TestLastDefinitionWinsLikeKubectlApply(t *testing.T) {
	set := parse(t, `
{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {k: first}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {k: second}}
`)
	if len(set.Objects) != 1 || dig(t, set.Objects[0].Body, "data", "k") != "second" {
		t.Errorf("objects = %v", set.Objects)
	}
	if len(set.Notes) != 1 || !strings.Contains(set.Notes[0], "ConfigMap/a") {
		t.Errorf("notes = %v, want one about ConfigMap/a", set.Notes)
	}
}

func TestCleanRemovesWhatTheServerAdded(t *testing.T) {
	set := parse(t, `
apiVersion: v1
kind: Service
metadata:
  name: web
  uid: 1234
  resourceVersion: "99"
  generation: 3
  creationTimestamp: "2026-01-01T00:00:00Z"
  managedFields: [{manager: kubectl}]
  labels: {app: web}
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: "{}"
    team: shop
spec:
  clusterIP: 10.0.0.7
  clusterIPs: [10.0.0.7]
  ports: [{port: 80}]
status: {loadBalancer: {}}
---
apiVersion: v1
kind: Service
metadata: {name: headless}
spec: {clusterIP: None}
`)
	Clean(set)
	want := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":        "web",
			"labels":      map[string]any{"app": "web"},
			"annotations": map[string]any{"team": "shop"},
		},
		"spec": map[string]any{"ports": []any{map[string]any{"port": int64(80)}}},
	}
	if got := set.Objects[0].Body; !reflect.DeepEqual(got, want) {
		t.Errorf("cleaned service:\n got %v\nwant %v", got, want)
	}
	if got := dig(t, set.Objects[1].Body, "spec", "clusterIP"); got != "None" {
		t.Errorf("headless service lost clusterIP None, got %v", got)
	}
}

// "kubectl get all -o yaml" also returns what controllers made. Those come back by
// themselves, applying them a second time would only get in the way.
func TestCleanDropsObjectsThatControllersMake(t *testing.T) {
	set := parse(t, `
{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}}
---
{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: web-1, ownerReferences: [{kind: Deployment, name: web, controller: true}]}}
---
{apiVersion: v1, kind: Pod, metadata: {name: web-1-x, ownerReferences: [{kind: ReplicaSet, name: web-1, controller: true}]}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: kube-root-ca.crt}}
---
{apiVersion: v1, kind: Secret, metadata: {name: tok}, type: kubernetes.io/service-account-token}
---
{apiVersion: discovery.k8s.io/v1, kind: EndpointSlice, metadata: {name: web-abc}}
---
{apiVersion: v1, kind: Endpoints, metadata: {name: web}}
---
{apiVersion: v1, kind: Event, metadata: {name: web.1}}
`)
	Clean(set)
	if got := names(set); !slices.Equal(got, []string{"Deployment/web"}) {
		t.Errorf("objects = %v, want only the Deployment", got)
	}
}

func TestCleanSkipsHelmTestsButKeepsInstallHooks(t *testing.T) {
	set := parse(t, `
{apiVersion: v1, kind: Pod, metadata: {name: web-test, annotations: {helm.sh/hook: test}}}
---
{apiVersion: batch/v1, kind: Job, metadata: {name: cleanup, annotations: {helm.sh/hook: "post-delete"}}}
---
{apiVersion: batch/v1, kind: Job, metadata: {name: migrate, annotations: {helm.sh/hook: "pre-install,pre-upgrade"}}}
`)
	Clean(set)
	if got := names(set); !slices.Equal(got, []string{"Job/migrate"}) {
		t.Errorf("objects = %v, want only the install hook", got)
	}
	if len(set.Notes) != 1 || !strings.Contains(set.Notes[0], "Pod/web-test") || !strings.Contains(set.Notes[0], "Job/cleanup") {
		t.Errorf("notes = %q", set.Notes)
	}
}

// One side may use data and the other stringData for the same value.
func TestCleanReadsSecretsAsText(t *testing.T) {
	set := parse(t, `
{apiVersion: v1, kind: Secret, metadata: {name: db}, data: {password: aHVudGVyMg==, key.bin: /wD/}, stringData: {user: app}}
`)
	Clean(set)
	body := set.Objects[0].Body
	if got := dig(t, body, "stringData", "password"); got != "hunter2" {
		t.Errorf("password = %v, want the decoded text", got)
	}
	if got := dig(t, body, "stringData", "user"); got != "app" {
		t.Errorf("user = %v", got)
	}
	if got := dig(t, body, "data", "key.bin"); got != "/wD/" {
		t.Errorf("binary value = %v, want it left as base64", got)
	}
	if _, still := body["data"].(map[string]any)["password"]; still {
		t.Error("password is in both data and stringData")
	}
}

// Generators such as controller-gen leave "creationTimestamp: null" behind, and a rollout
// restart leaves a time stamp. Neither is a difference between two configs.
func TestCleanLooksInsideTemplates(t *testing.T) {
	set := parse(t, `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: db, annotations: null}
spec:
  template:
    metadata:
      creationTimestamp: null
      annotations: {kubectl.kubernetes.io/restartedAt: "2026-01-01T00:00:00Z"}
      labels: {app: db}
  volumeClaimTemplates:
  - metadata: {name: data, creationTimestamp: "2026-01-01T00:00:00Z"}
    status: {phase: Pending}
`)
	Clean(set)
	want := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "StatefulSet",
		"metadata":   map[string]any{"name": "db"},
		"spec": map[string]any{
			"template":             map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "db"}}},
			"volumeClaimTemplates": []any{map[string]any{"metadata": map[string]any{"name": "data"}}},
		},
	}
	if got := set.Objects[0].Body; !reflect.DeepEqual(got, want) {
		t.Errorf("cleaned:\n got %v\nwant %v", got, want)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func configMap(name string) string {
	return fmt.Sprintf("{apiVersion: v1, kind: ConfigMap, metadata: {name: %s}}\n", name)
}

func TestLoadReadsDirectoriesFilesAndStdin(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "app", "b.yaml"), configMap("b"))
	write(t, filepath.Join(dir, "app", "a.yml"), configMap("a"))
	write(t, filepath.Join(dir, "app", "deep", "c.json"), `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"c"}}`)
	write(t, filepath.Join(dir, "app", "README.md"), "not yaml: [")
	write(t, filepath.Join(dir, "extra.yaml"), configMap("d"))

	set, err := Load([]string{filepath.Join(dir, "app"), filepath.Join(dir, "extra.yaml"), "-"}, strings.NewReader(configMap("e")))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ConfigMap/a", "ConfigMap/b", "ConfigMap/c", "ConfigMap/d", "ConfigMap/e"}
	if got := names(set); !slices.Equal(got, want) {
		t.Errorf("objects = %v, want %v", got, want)
	}
}

// kubisect find --good <(helm template ...) hands over a pipe, not a file.
func TestLoadReadsFromAPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	go func() {
		defer w.Close()
		fmt.Fprint(w, configMap("piped"))
	}()
	path := fmt.Sprintf("/dev/fd/%d", r.Fd())
	if _, err := os.Stat(path); err != nil {
		t.Skip("no /dev/fd here")
	}
	set, err := Load([]string{path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(set); !slices.Equal(got, []string{"ConfigMap/piped"}) {
		t.Errorf("objects = %v", got)
	}
}

func TestLoadExplainsHowToRenderChartsAndKustomizations(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "chart", "Chart.yaml"), "name: shop\n")
	write(t, filepath.Join(dir, "overlay", "kustomization.yaml"), "resources: []\n")
	for sub, want := range map[string]string{"chart": "helm template", "overlay": "kubectl kustomize"} {
		_, err := Load([]string{filepath.Join(dir, sub)}, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v does not mention %q", sub, err, want)
		}
	}
}

func TestLoadRejectsAnEmptyResult(t *testing.T) {
	_, err := Load([]string{"-"}, strings.NewReader("# nothing\n"))
	if err == nil || !strings.Contains(err.Error(), "no Kubernetes objects") {
		t.Errorf("err = %v", err)
	}
}

func TestAlignPutsBothSidesInOneNamespace(t *testing.T) {
	good := parse(t, `
{apiVersion: v1, kind: Namespace, metadata: {name: staging}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: app, namespace: staging}, data: {db: "db.staging.svc.cluster.local:5432", url: "https://staging.example.com"}}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRoleBinding, metadata: {name: view}, subjects: [{kind: ServiceAccount, name: web, namespace: staging}]}
`)
	bad := parse(t, `
{apiVersion: v1, kind: ConfigMap, metadata: {name: app, namespace: prod}, data: {db: "db.prod.svc.cluster.local:5432"}}
---
{apiVersion: v1, kind: Service, metadata: {name: web}}
`)
	namespace, notes := Align(good, bad)
	if namespace != "prod" {
		t.Errorf("namespace = %q, want prod", namespace)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "staging") {
		t.Errorf("notes = %v", notes)
	}
	if got := good.Objects[0].Key.Name; got != "prod" {
		t.Errorf("Namespace object is called %q", got)
	}
	app := good.Objects[1]
	if app.Key.Namespace != "prod" || dig(t, app.Body, "metadata", "namespace") != "prod" {
		t.Errorf("ConfigMap is in %q", app.Key.Namespace)
	}
	if got := dig(t, app.Body, "data", "db"); got != "db.prod.svc.cluster.local:5432" {
		t.Errorf("cluster DNS name = %v", got)
	}
	if got := dig(t, app.Body, "data", "url"); got != "https://staging.example.com" {
		t.Errorf("public URL was rewritten to %v", got)
	}
	subject := dig(t, good.Objects[2].Body, "subjects").([]any)[0].(map[string]any)
	if subject["namespace"] != "prod" {
		t.Errorf("subject namespace = %v", subject["namespace"])
	}
	if got := good.Objects[2].Key.Namespace; got != "" {
		t.Errorf("cluster-wide object got namespace %q", got)
	}
	if got := bad.Objects[1].Key.Namespace; got != "prod" {
		t.Errorf("Service without a namespace is in %q", got)
	}
}

func TestAlignLeavesSeveralNamespacesAlone(t *testing.T) {
	text := `
{apiVersion: v1, kind: ConfigMap, metadata: {name: a, namespace: one}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: a, namespace: two}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: b}}
`
	good, bad := parse(t, text), parse(t, text)
	namespace, _ := Align(good, bad)
	if namespace != "default" {
		t.Errorf("namespace = %q, want default", namespace)
	}
	for i, want := range []string{"one", "two", "default"} {
		if got := good.Objects[i].Key.Namespace; got != want {
			t.Errorf("object %d is in %q, want %q", i, got, want)
		}
	}
}

// Many repositories have a Namespace object and leave the rest to "kubectl apply -n".
func TestAlignTakesTheNamespaceFromANamespaceObject(t *testing.T) {
	good := parse(t, "{apiVersion: v1, kind: Namespace, metadata: {name: shop}}\n---\n{apiVersion: v1, kind: Service, metadata: {name: web}}")
	bad := good.Clone()
	if namespace, _ := Align(good, bad); namespace != "shop" {
		t.Errorf("namespace = %q, want shop", namespace)
	}
	if got := good.Objects[1].Key.Namespace; got != "shop" {
		t.Errorf("Service is in %q", got)
	}
}

func TestCloneIsIndependent(t *testing.T) {
	set := parse(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {k: v}, list: [{x: 1}]}`)
	clone := set.Clone()
	clone.Objects[0].Body["data"].(map[string]any)["k"] = "changed"
	clone.Objects[0].Body["list"].([]any)[0].(map[string]any)["x"] = int64(2)
	if dig(t, set.Objects[0].Body, "data", "k") != "v" {
		t.Error("changing the clone changed the original map")
	}
	if set.Objects[0].Body["list"].([]any)[0].(map[string]any)["x"] != int64(1) {
		t.Error("changing the clone changed the original list")
	}
}

func TestYAMLRoundTrips(t *testing.T) {
	set := parse(t, "{apiVersion: v1, kind: ConfigMap, metadata: {name: a}, data: {k: \"yes\"}}\n---\n{apiVersion: v1, kind: Service, metadata: {name: b}}")
	text := set.YAML()
	if again := parse(t, text); !reflect.DeepEqual(set.Objects, again.Objects) {
		t.Errorf("round trip changed the objects:\n%s", text)
	}
	if text := (Object{}).YAML(); text != "" {
		t.Errorf("an object that does not exist is written as %q", text)
	}
}
