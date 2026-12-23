package lab

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/clustertest"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/sandbox"
)

var _ Box = (*sandbox.Sandbox)(nil)

func file(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func deployment(image string) string {
	return "{apiVersion: apps/v1, kind: Deployment, metadata: {name: web, uid: x}, spec: {template: {spec: {initContainers: [{name: init, image: 'busybox:1'}], containers: [{name: web, image: '" + image + "'}]}}}}"
}

func TestLoadReadsBothSidesAndWhatTheyShare(t *testing.T) {
	good, bad := file(t, deployment("shop:1")), file(t, deployment("shop:2")+"\n---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: both}, data: {own: '1'}}")
	shared := file(t, "{apiVersion: v1, kind: Service, metadata: {name: db}}\n---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: both}, data: {shared: '1'}}")
	g, b, err := Load(good, bad, []string{shared}, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := func(set *manifest.Set) (all []string) {
		for _, o := range set.Objects {
			all = append(all, o.Key.String())
		}
		slices.Sort(all)
		return all
	}
	want := []string{"ConfigMap/both", "Deployment/web", "Service/db"}
	if !slices.Equal(names(g), want) || !slices.Equal(names(b), want) {
		t.Errorf("good = %v, bad = %v", names(g), names(b))
	}
	if o, _ := b.Get(manifest.Key{Kind: "ConfigMap", Name: "both"}); manifest.Text(o.Body, "data", "own") != "1" {
		t.Error("the shared file replaced an object of the app")
	}
	if manifest.At(g.Objects[0].Body, "metadata", "uid") != nil {
		t.Error("the config was not cleaned")
	}
}

func TestLoadNamesTheSideThatIsWrong(t *testing.T) {
	good := file(t, deployment("shop:1"))
	if _, _, err := Load(good, "/no/such/file", nil, nil); err == nil || !strings.Contains(err.Error(), "bad config") {
		t.Errorf("err = %v", err)
	}
	if _, _, err := Load("-", "-", nil, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "standard input") {
		t.Errorf("err = %v", err)
	}
	if _, _, err := Load(good, file(t, "# nothing"), nil, nil); err == nil || !strings.Contains(err.Error(), "bad config") {
		t.Errorf("an empty config: err = %v", err)
	}
}

func TestStartCopiesTheImagesOfBothSides(t *testing.T) {
	good, bad, err := Load(file(t, deployment("shop:1")), file(t, deployment("shop:2")), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	box := &clustertest.Cluster{Local: []string{"shop:2", "busybox:1", "other:1"}, Crash: func(*manifest.Set) string { return "" }}
	l := New(box, Options{})
	session := l.Start(t.Context(), good, bad, nil)
	if notes := strings.Join(session.Notes(), "\n"); !strings.Contains(notes, "busybox:1, shop:2") {
		t.Errorf("notes = %q", notes)
	}
}
