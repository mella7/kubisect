package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/mella7/kubisect/internal/clustertest"
	"github.com/mella7/kubisect/internal/lab"
	"github.com/mella7/kubisect/internal/manifest"
)

func write(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func config(mode string) string {
	return `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  template:
    spec:
      containers: [{name: web, image: shop:1, env: [{name: MODE, value: ` + mode + `}, {name: DB_PASSWORD, value: hunter22-` + mode + `}, {name: COLOR, value: ` + mode + `ish}]}]
`
}

// brokenWhenFast crashes for one of the two values of MODE, and prints a password.
func brokenWhenFast(config *manifest.Set) string {
	for _, env := range manifest.Maps(manifest.Containers(config.Objects[0].PodSpec())[0], "env") {
		if env["name"] == "MODE" && env["value"] == "fast" {
			return "connecting with hunter22-fast\nValueError: MODE fast is not supported"
		}
	}
	return ""
}

type result struct {
	code        int
	out, errOut string
	box         *clustertest.Cluster
}

// run runs a command line. Waiting for apps takes no time, because the clock is simulated.
func run(t *testing.T, crash func(*manifest.Set) string, args ...string) (r result) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var out, errOut bytes.Buffer
		a := app{in: strings.NewReader(""), out: &out, err: &errOut}
		a.open = func(_ context.Context, options lab.Options) (*lab.Lab, error) {
			r.box = &clustertest.Cluster{Crash: crash}
			return lab.New(r.box, options), nil
		}
		a.remove = func(name string) (bool, error) { return name == "kubisect", nil }
		r.code = a.run(t.Context(), args)
		r.out, r.errOut = out.String(), errOut.String()
	})
	if strings.Contains(r.out+r.errOut, "hunter22") {
		t.Errorf("a password got out:\n%s\n%s", r.out, r.errOut)
	}
	if r.box != nil && !r.box.Closed {
		t.Error("the sandbox was left open")
	}
	return r
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q is missing in:\n%s", part, text)
		}
	}
}

func TestFindShowsTheCause(t *testing.T) {
	r := run(t, brokenWhenFast, "find", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast")))
	if r.code != 0 {
		t.Errorf("exit code %d\n%s", r.code, r.errOut)
	}
	contains(t, r.out, "CAUSE   1 of 3 differences", "containers[web].env[MODE].value", "good: slow", "bad:  fast", "ValueError: MODE fast", "PROOF")
	contains(t, r.errOut, "the good config", "works", "the bad config", "breaks")
	if strings.Contains(r.out, "TESTED") {
		t.Error("find also tests fixes")
	}
}

func TestFixTestsRepairsAndWritesTheResult(t *testing.T) {
	good, bad := write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast"))
	target := filepath.Join(t.TempDir(), "fixed.yaml")
	r := run(t, brokenWhenFast, "fix", good, bad, "--out", target)
	if r.code != 0 {
		t.Errorf("exit code %d\n%s", r.code, r.errOut)
	}
	contains(t, r.out, "TESTED", "Set containers[web].env[MODE].value back to slow", "BEST FIX")
	contains(t, r.errOut, target)
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	// The file is for the user's cluster, so it has the real values.
	contains(t, string(written), "hunter22-fast", "value: slow", "fastish")
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}

	r = run(t, brokenWhenFast, "fix", good, bad, "--out", target)
	if r.code != 1 || !strings.Contains(r.errOut, "exists") || r.box != nil {
		t.Errorf("the file was overwritten, or this was noticed late: exit code %d, %s", r.code, r.errOut)
	}
}

type closing struct {
	*clustertest.Cluster
	first func()
}

func (c closing) Close() error {
	c.first()
	return c.Cluster.Close()
}

// Removing the cluster takes a while. Nobody should have to wait for that to see the answer.
func TestReportComesBeforeTheCleanUp(t *testing.T) {
	good, bad := write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast"))
	target := filepath.Join(t.TempDir(), "fixed.yaml")
	synctest.Test(t, func(t *testing.T) {
		var out, errOut bytes.Buffer
		box := closing{&clustertest.Cluster{Crash: brokenWhenFast}, func() {
			contains(t, out.String(), "BEST FIX")
			contains(t, errOut.String(), target)
		}}
		a := app{in: strings.NewReader(""), out: &out, err: &errOut, open: func(_ context.Context, options lab.Options) (*lab.Lab, error) {
			return lab.New(box, options), nil
		}}
		if code := a.run(t.Context(), []string{"fix", good, bad, "--out", target}); code != 0 || !box.Closed {
			t.Errorf("exit code %d, closed: %v", code, box.Closed)
		}
	})
}

func TestJSONIsAllThatIsOnStandardOutput(t *testing.T) {
	r := run(t, brokenWhenFast, "fix", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast")), "-o", "json")
	var document map[string]any
	if err := json.Unmarshal([]byte(r.out), &document); err != nil {
		t.Fatalf("%v\n%s", err, r.out)
	}
	if document["status"] != "found" {
		t.Errorf("status = %v", document["status"])
	}
	r = run(t, brokenWhenFast, "fix", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast")), "-o", "markdown")
	contains(t, r.out, "### kubisect: 1 of 3 differences", "```diff")
}

func TestExitCodesTellHowItEnded(t *testing.T) {
	works := func(*manifest.Set) string { return "" }
	broken := func(*manifest.Set) string { return "Error: no database" }
	good, bad := write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast"))
	for _, test := range []struct {
		name  string
		crash func(*manifest.Set) string
		args  []string
		code  int
		says  string
	}{
		{"bad works", works, []string{"find", good, bad}, 3, "The bad config works"},
		{"good fails", broken, []string{"find", good, bad}, 4, "The good config does not work"},
		{"identical", nil, []string{"find", good, good}, 3, "The two configs are the same"},
		{"out of tries", brokenWhenFast, []string{"find", good, bad, "--max-runs", "2"}, 5, "Stopped"},
		{"no such file", nil, []string{"find", good, "/no/such.yaml"}, 1, "no such file"},
		{"one config", nil, []string{"find", good}, 1, "GOOD BAD"},
		{"unknown format", nil, []string{"find", good, bad, "-o", "xml"}, 1, "xml"},
		{"unknown command", nil, []string{"finde"}, 1, "finde"},
	} {
		r := run(t, test.crash, test.args...)
		if r.code != test.code || !strings.Contains(r.out+r.errOut, test.says) {
			t.Errorf("%s: exit code %d, want %d\n%s\n%s", test.name, r.code, test.code, r.out, r.errOut)
		}
		if test.crash == nil && r.box != nil {
			t.Errorf("%s: a cluster was started for nothing", test.name)
		}
	}
}

func TestSandboxThatDoesNotStart(t *testing.T) {
	var out, errOut bytes.Buffer
	a := app{in: strings.NewReader(""), out: &out, err: &errOut, open: func(context.Context, lab.Options) (*lab.Lab, error) {
		return nil, errors.New("cannot use docker: is it running?")
	}}
	code := a.run(t.Context(), []string{"find", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast"))})
	if code != 1 || !strings.Contains(errOut.String(), "cannot use docker") || out.Len() > 0 {
		t.Errorf("exit code %d, %q, %q", code, out.String(), errOut.String())
	}
}

func TestDiffNeedsNoCluster(t *testing.T) {
	r := run(t, nil, "diff", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast")))
	if r.code != 0 || r.box != nil {
		t.Errorf("exit code %d, cluster started: %v", r.code, r.box != nil)
	}
	contains(t, r.out, "Deployment/web containers[web].env[MODE].value (slow > fast)", "3 differences")
	r = run(t, nil, "diff", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("slow")))
	contains(t, r.out, "0 differences")
	r = run(t, nil, "diff", write(t, "good.yaml", config("slow")), write(t, "bad.yaml", strings.Replace(config("slow"), "slow", "fast", 1)))
	contains(t, r.out, "1 difference\n")
}

func TestCleanSaysWhetherThereWasSomething(t *testing.T) {
	contains(t, run(t, nil, "clean").errOut, "removed")
	contains(t, run(t, nil, "clean", "--sandbox", "other").errOut, "nothing to remove")
}

func TestVersion(t *testing.T) {
	if r := run(t, nil, "version"); r.code != 0 || !strings.HasPrefix(r.out, "kubisect ") {
		t.Errorf("exit code %d, %q", r.code, r.out)
	}
}

func TestInterruptedSearchStillReports(t *testing.T) {
	good, bad := write(t, "good.yaml", config("slow")), write(t, "bad.yaml", config("fast"))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var out, errOut bytes.Buffer
		box := &clustertest.Cluster{}
		box.Crash = func(config *manifest.Set) string {
			if len(box.Applied) == 3 {
				cancel()
			}
			return brokenWhenFast(config)
		}
		a := app{in: strings.NewReader(""), out: &out, err: &errOut, open: func(_ context.Context, options lab.Options) (*lab.Lab, error) {
			return lab.New(box, options), nil
		}}
		if code := a.run(ctx, []string{"find", good, bad}); code != 5 {
			t.Errorf("exit code %d", code)
		}
		contains(t, out.String(), "Stopped early", "MODE")
		if !box.Closed {
			t.Error("the sandbox was left open")
		}
	})
}
