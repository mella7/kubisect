package report

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/fix"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/verdict"
)

var update = flag.Bool("update", false, "write the golden files instead of comparing with them")

const goodConfig = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 1
  template:
    spec:
      containers:
      - {name: web, image: shop:1, env: [{name: API_TOKEN, value: tok-staging-1}]}
`

const badConfig = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 5
  template:
    spec:
      containers:
      - {name: web, image: shop:1, env: [{name: API_TOKEN, value: tok-production-1}], securityContext: {readOnlyRootFilesystem: true}}
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: web}
`

const fixedConfig = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 5
  template:
    spec:
      containers:
      - {name: web, image: shop:1, env: [{name: API_TOKEN, value: tok-production-1}], securityContext: {readOnlyRootFilesystem: true}, volumeMounts: [{name: tmp, mountPath: /tmp}]}
      volumes: [{name: tmp, emptyDir: {}}]
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: web}
`

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func change(t *testing.T, ending string) delta.Change {
	t.Helper()
	for _, c := range delta.Compare(parse(t, goodConfig), parse(t, badConfig)).Changes() {
		if strings.HasSuffix(c.Object.String()+" "+c.Path.String(), ending) {
			return c
		}
	}
	t.Fatalf("no change ends with %q", ending)
	return delta.Change{}
}

var crash = verdict.Failure{
	Class: verdict.Crash, Workload: "Deployment/web", Container: "web", ExitCode: 1,
	Log: []string{"starting with tok-production-1", "Traceback (most recent call last):", "OSError: [Errno 30] Read-only file system: '/tmp/cache'"},
}

func found(t *testing.T) *engine.Report {
	bad, fixed := parse(t, badConfig), parse(t, fixedConfig)
	other := crash
	other.Log = []string{"PermissionError: /tmp/cache"}
	return &engine.Report{
		Status: engine.Found, Differences: 4, Runs: 11, Took: 92 * time.Second, Bad: bad, Fixed: fixed, Symptom: &crash,
		Untestable: []delta.Change{change(t, "spec.replicas"), change(t, "HorizontalPodAutoscaler/web ")},
		Notes:      []string{"replicas set to 1: Deployment/web (was 5)"},
		Causes: []engine.Cause{{
			Changes: []delta.Change{change(t, "readOnlyRootFilesystem")}, Symptom: crash, Narrowed: []int{2, 1},
			Fixes: []fix.Tried{
				{Candidate: fix.Candidate{Title: "Keep the filesystem read-only, but make /tmp writable", Config: fixed}, Works: true, Lines: 6},
				{Candidate: fix.Candidate{Title: "Remove containers[web].securityContext.readOnlyRootFilesystem", Undo: true, Config: bad}, Works: true, Lines: 2, Weaker: []string{"Deployment/web: container web can write to its whole filesystem"}},
				{Candidate: fix.Candidate{Title: "Run web as user 10001", Config: bad}, Failure: &other, Lines: 1},
				{Candidate: fix.Candidate{Title: "Run web privileged", Config: bad}, Refused: errors.New("Deployment/web: container web is privileged"), Lines: 1},
			},
		}},
	}
}

func reports(t *testing.T) map[string]*engine.Report {
	two := found(t)
	two.Causes = append(two.Causes, engine.Cause{
		Changes: []delta.Change{change(t, "env[API_TOKEN].value"), change(t, "readOnlyRootFilesystem")},
		Symptom: verdict.Failure{Class: verdict.Readiness, Workload: "Deployment/web", Container: "web", Message: "Readiness probe failed: 500 for tok-production-1"},
	})
	two.Causes[0].Fixes, two.Fixed = nil, nil
	partly := found(t)
	partly.Status, partly.Fixed, partly.Causes[0].Fixes = engine.Stopped, nil, nil
	partly.Suspects = []delta.Change{change(t, "env[API_TOKEN].value")}
	partly.Untestable = partly.Untestable[:1]
	unproven, more := found(t), found(t)
	for _, r := range []*engine.Report{unproven, more} {
		r.Status, r.Fixed, r.Causes[0].Fixes = engine.Stopped, nil, nil
	}
	more.Left = &two.Causes[1].Symptom
	halfway := found(t)
	halfway.Interrupted, halfway.Fixed, halfway.Causes[0].Fixes = true, nil, halfway.Causes[0].Fixes[2:3]
	pull := verdict.Failure{Class: verdict.Image, Workload: "Deployment/web", Container: "web", Message: "pull access denied for shop, repository does not exist or may require 'docker login'"}
	return map[string]*engine.Report{
		"found":      found(t),
		"two-causes": two,
		"partly":     partly,
		"unproven":   unproven,
		"halfway":    halfway,
		"more":       more,
		"bad-works":  {Status: engine.BadWorks, Differences: 4, Runs: 2, Took: 21 * time.Second, Untestable: found(t).Untestable, Notes: found(t).Notes},
		"good-fails": {Status: engine.GoodFails, Differences: 4, Runs: 1, Took: 26 * time.Second, Symptom: &pull},
		"stopped":    {Status: engine.Stopped, Differences: 40, Runs: 6, Took: time.Minute, Symptom: &crash, Suspects: []delta.Change{change(t, "env[API_TOKEN].value"), change(t, "readOnlyRootFilesystem")}},
		"identical":  {Status: engine.Identical},
		"untestable": {Status: engine.Untestable, Differences: 2, Untestable: found(t).Untestable},
	}
}

func TestGolden(t *testing.T) {
	for name, r := range reports(t) {
		document := New(r, redact.New(parse(t, goodConfig), parse(t, badConfig)))
		data, err := json.MarshalIndent(document, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		for ending, got := range map[string]string{"txt": document.Text(false), "md": document.Markdown(), "json": string(data) + "\n"} {
			if strings.Contains(got, "tok-") {
				t.Errorf("%s.%s gives a secret away:\n%s", name, ending, got)
			}
			got = hidden.ReplaceAllString(got, "hidden-xxxxxx")
			path := filepath.Join("testdata", name+"."+ending)
			if *update {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				continue
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("%s changed, run the test with -update and look at the difference:\n%s", path, got)
			}
		}
	}
}

func TestColorsOnlyAddColors(t *testing.T) {
	for name, r := range reports(t) {
		document := New(r, redact.New(parse(t, goodConfig), parse(t, badConfig)))
		plain, colored := document.Text(false), document.Text(true)
		if strings.Contains(plain, "\x1b") {
			t.Errorf("%s: colors in plain text", name)
		}
		if ansi.ReplaceAllString(colored, "") != plain {
			t.Errorf("%s: colors change the text", name)
		}
	}
}

var (
	hidden = regexp.MustCompile(`hidden-[0-9a-f]{6}`)
	ansi   = regexp.MustCompile("\x1b\\[[0-9]+m")
)

func TestOneLineSaysWhichSideHasABlock(t *testing.T) {
	block := map[string]any{"a": int64(1), "b": int64(2)}
	for want, c := range map[string]Change{
		"Deployment/web x (1 > 2)":                     {Object: "Deployment/web", Path: "x", Op: delta.Replace, Good: int64(1), Bad: int64(2)},
		"Deployment/web x ((not set) > true)":          {Object: "Deployment/web", Path: "x", Op: delta.Add, Bad: true},
		"Deployment/web x (only in the bad config)":    {Object: "Deployment/web", Path: "x", Op: delta.Add, Bad: block},
		"Deployment/web x (missing in the bad config)": {Object: "Deployment/web", Path: "x", Op: delta.Remove, Good: block},
		"Deployment/web x (order)":                     {Object: "Deployment/web", Path: "x", Op: delta.Reorder, Good: []string{"a", "b"}, Bad: []string{"b", "a"}},
		"Deployment/web x (changed)":                   {Object: "Deployment/web", Path: "x", Op: delta.Replace, Good: strings.Repeat("a", 60), Bad: strings.Repeat("b", 60)},
	} {
		if got := c.String(); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

// What Kubernetes says and what the app says are both needed: the probe asks port 80, and the
// app has just told that it listens on another one.
func TestEvidenceHasBothSides(t *testing.T) {
	probe := verdict.Failure{Class: verdict.Readiness, Message: "Readiness probe failed: Get \"http://10.0.0.7:80/\": connect: connection refused", Log: []string{"loading", "Serving HTTP on 0.0.0.0 port 8080"}}
	for name, test := range map[string]struct {
		failure verdict.Failure
		want    []string
	}{
		"probe":      {probe, []string{probe.Message, "loading", "Serving HTTP on 0.0.0.0 port 8080"}},
		"crash":      {crash, []string{"OSError: [Errno 30] Read-only file system: '/tmp/cache'"}},
		"no log":     {verdict.Failure{Class: verdict.Config, Message: "couldn't find key a"}, []string{"couldn't find key a"}},
		"same words": {verdict.Failure{Class: verdict.Check, Message: "no answer", Log: []string{"no answer"}}, []string{"no answer"}},
		"nothing":    {verdict.Failure{Class: verdict.OutOfMemory}, nil},
		"empty":      {verdict.Failure{Class: verdict.Readiness, Message: "Readiness probe failed: ", Log: []string{"cannot reach the api"}}, []string{"Readiness probe failed", "cannot reach the api"}},
	} {
		if got := evidence(Failure{Failure: test.failure}); !slices.Equal(got, test.want) {
			t.Errorf("%s:\ngot  %q\nwant %q", name, got, test.want)
		}
	}
}
