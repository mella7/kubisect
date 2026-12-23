package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/trial"
	"github.com/mella7/kubisect/internal/verdict"
)

// scripted stands in for the sandbox: behave says what is wrong with a config.
type scripted struct {
	behave func(config *manifest.Set) []verdict.Failure
	plans  []trial.Plan
	wasUp  bool
}

func (s *scripted) Run(_ context.Context, config *manifest.Set, plan trial.Plan) (trial.Result, error) {
	s.plans = append(s.plans, plan)
	var failures []verdict.Failure
	var rejected []manifest.Key
	for _, f := range s.behave(config) {
		if f.Class == verdict.Rejected {
			kind, name, _ := strings.Cut(f.Workload, "/")
			key := manifest.Key{Kind: kind, Namespace: "default", Name: name}
			if plan.Normal.Rejected[key] {
				continue
			}
			rejected = append(rejected, key)
		}
		failures = append(failures, f)
	}
	if len(failures) == 0 {
		return trial.Result{Healthy: true, WasUp: true, ReadyAfter: 2 * time.Second, Lasted: max(4*time.Second, plan.MustLast)}, nil
	}
	if plan.Target != nil {
		slices.SortStableFunc(failures, func(a, _ verdict.Failure) int {
			if verdict.Same(a, *plan.Target) {
				return -1
			}
			return 0
		})
	}
	return trial.Result{Failures: failures, Rejected: rejected, FailedAfter: 3 * time.Second, WasUp: s.wasUp}, nil
}

// config is a Deployment with the given container fields, some environment variables, and
// other objects behind it.
func config(container string, env map[string]string, more ...string) string {
	var pairs []string
	for name, value := range env {
		pairs = append(pairs, fmt.Sprintf("{name: %s, value: %q}", name, value))
	}
	slices.Sort(pairs)
	if container != "" {
		container += ", "
	}
	text := "{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {replicas: 1, template: {spec: {containers: [{name: web, image: web:1, " +
		container + "env: [" + strings.Join(pairs, ", ") + "]}]}}}}"
	return strings.Join(append([]string{text}, more...), "\n---\n")
}

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	manifest.Clean(set)
	return set
}

// noise is environment variables that differ but do not matter.
func noise(value string, n int) map[string]string {
	env := map[string]string{}
	for i := range n {
		env[fmt.Sprintf("NOISE_%02d", i)] = value
	}
	return env
}

func with(env map[string]string, name, value string) map[string]string {
	env[name] = value
	return env
}

func web(set *manifest.Set) map[string]any {
	for _, o := range set.Objects {
		if o.Key.Kind == "Deployment" {
			return manifest.Containers(o.PodSpec())[0]
		}
	}
	return nil
}

func variable(set *manifest.Set, name string) string {
	for _, env := range manifest.Maps(web(set), "env") {
		if env["name"] == name {
			return manifest.Text(env, "value")
		}
	}
	return ""
}

func crash(line string) verdict.Failure {
	return verdict.Failure{Class: verdict.Crash, Workload: "Deployment/web", Container: "web", ExitCode: 1, Log: []string{line}}
}

func when(broken bool, f verdict.Failure) []verdict.Failure {
	if broken {
		return []verdict.Failure{f}
	}
	return nil
}

func run(t *testing.T, options Options, good, bad string, behave func(*manifest.Set) []verdict.Failure) (*Report, *scripted) {
	t.Helper()
	runner := &scripted{behave: behave}
	e := &Engine{Runner: runner, Knows: func(k manifest.Key) bool { return k.Group != "monitoring.coreos.com" }, Options: options}
	report, err := e.Find(t.Context(), parse(t, good), parse(t, bad))
	if err != nil {
		t.Fatal(err)
	}
	return report, runner
}

func paths(changes []delta.Change) []string {
	var all []string
	for _, c := range changes {
		text := c.Path.Short()
		if text == "" {
			text = c.Object.String()
		}
		all = append(all, text)
	}
	return all
}

func wantCauses(t *testing.T, r *Report, want ...[]string) {
	t.Helper()
	if r.Status != Found {
		t.Fatalf("status = %s, symptom %+v", r.Status, r.Symptom)
	}
	var got [][]string
	for _, cause := range r.Causes {
		got = append(got, paths(cause.Changes))
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("causes = %q, want %q", got, want)
	}
}

func TestFindsTheOneChangeThatMatters(t *testing.T) {
	good := config("", with(noise("a", 40), "MODE", "fast"))
	bad := config("", with(noise("b", 40), "MODE", "slow"))
	r, runner := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		return when(variable(s, "MODE") == "slow", crash("something obscure"))
	})
	wantCauses(t, r, []string{"containers[web].env[MODE].value"})
	if narrowed := r.Causes[0].Narrowed; r.Differences != 41 || narrowed[0] != 41 || narrowed[len(narrowed)-1] != 1 {
		t.Errorf("differences = %d, narrowed = %v", r.Differences, narrowed)
	}
	if r.Runs != len(runner.plans) || r.Runs > 16 {
		t.Errorf("%d runs reported, %d done", r.Runs, len(runner.plans))
	}
}

func TestTheLogMakesItFast(t *testing.T) {
	good := config("", with(noise("a", 40), "DATABASE_URL", "db"))
	bad := config("", noise("b", 40))
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		return when(variable(s, "DATABASE_URL") == "", crash("KeyError: 'DATABASE_URL'"))
	})
	wantCauses(t, r, []string{"containers[web].env[DATABASE_URL]"})
	if r.Runs > 4 { // good, bad, one guess, and the proof
		t.Errorf("%d runs, want at most 4", r.Runs)
	}
}

func TestLooksInsideABlock(t *testing.T) {
	good := config("", nil)
	bad := config("securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, runAsUser: 1000}", nil)
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		return when(manifest.At(web(s), "securityContext", "readOnlyRootFilesystem") == true, crash("Read-only file system: '/tmp/x'"))
	})
	wantCauses(t, r, []string{"containers[web].securityContext.readOnlyRootFilesystem"})
}

func TestLooksInsideAnEmbeddedFile(t *testing.T) {
	file := func(lines string) string {
		return "{apiVersion: v1, kind: ConfigMap, metadata: {name: nginx}, data: {nginx.conf: \"" + lines + "\"}}"
	}
	good := config("", nil, file(`user web;\nworkers 1;\nlisten 8080;\nroot /srv;\nlog off;\n`))
	bad := config("", nil, file(`user web;\nworkers 4;\nlisten 8080;\nroot /missing;\nlog on;\n`))
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		o, _ := s.Get(manifest.Key{Kind: "ConfigMap", Namespace: "default", Name: "nginx"})
		return when(strings.Contains(manifest.Text(o.Body, "data", "nginx.conf"), "/missing"), crash("no such directory"))
	})
	wantCauses(t, r, []string{"data[nginx.conf]:4"})
}

func TestChangesThatOnlyFailTogether(t *testing.T) {
	good := config("resources: {limits: {memory: 256Mi}}", with(noise("a", 10), "CACHE_MB", "20"))
	bad := config("resources: {limits: {memory: 128Mi}}", with(noise("b", 10), "CACHE_MB", "150"))
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		small := manifest.Text(web(s), "resources", "limits", "memory") == "128Mi"
		return when(small && variable(s, "CACHE_MB") == "150", verdict.Failure{Class: verdict.OutOfMemory, Workload: "Deployment/web", Container: "web"})
	})
	wantCauses(t, r, []string{"containers[web].env[CACHE_MB].value", "containers[web].resources.limits.memory"})
}

// The missing key hides that the probe is wrong as well. Both have to be found.
func TestIndependentCausesAreAllFound(t *testing.T) {
	good := config("readinessProbe: {httpGet: {port: 8080}}", with(noise("a", 10), "KEY", "right"))
	bad := config("readinessProbe: {httpGet: {port: 80}}", with(noise("b", 10), "KEY", "wrong"))
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		if variable(s, "KEY") == "wrong" {
			return []verdict.Failure{{Class: verdict.Config, Workload: "Deployment/web", Container: "web", Message: "couldn't find key wrong"}}
		}
		return when(manifest.Text(web(s), "readinessProbe", "httpGet", "port") == "80",
			verdict.Failure{Class: verdict.Readiness, Workload: "Deployment/web", Container: "web", Message: "connection refused"})
	})
	wantCauses(t, r, []string{"containers[web].env[KEY].value"}, []string{"containers[web].readinessProbe.httpGet.port"})
	if r.Causes[0].Symptom.Class != verdict.Config || r.Causes[1].Symptom.Class != verdict.Readiness {
		t.Errorf("symptoms = %s, %s", r.Causes[0].Symptom.Class, r.Causes[1].Symptom.Class)
	}
}

// NEW without OLD_REMOVED fails like the real problem does, but only in a half-changed config
// that nobody runs. It must not be blamed.
func TestCausesThatOnlyExistInHalfChangedConfigsAreDropped(t *testing.T) {
	good := config("", map[string]string{"REAL": "good", "COMPAT": "off"})
	bad := config("", map[string]string{"REAL": "bad", "COMPAT": "on", "NEW": "1"})
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		half := variable(s, "NEW") == "1" && variable(s, "COMPAT") == "off"
		return when(variable(s, "REAL") == "bad" || half, crash("error: NEW is not supported"))
	})
	wantCauses(t, r, []string{"containers[web].env[REAL].value"})
}

func TestOnlyTheSameFailureCounts(t *testing.T) {
	good := config("", map[string]string{"A": "1", "B": "1", "C": "1"})
	bad := config("", map[string]string{"A": "2", "B": "2", "C": "2"})
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		a, b, c := variable(s, "A") == "2", variable(s, "B") == "2", variable(s, "C") == "2"
		if b && !c { // a problem of its own that the full bad config does not have
			return []verdict.Failure{crash("ValueError: B needs C")}
		}
		return when(a, crash("KeyError: 'token'"))
	})
	wantCauses(t, r, []string{"containers[web].env[A].value"})
}

// On a machine that is out of memory, an app can fail in ways that it normally does not. That
// must not put innocent changes next to the real one.
func TestAnOddFailureGetsASecondLook(t *testing.T) {
	good := config("", with(noise("a", 10), "TOKEN", "right"))
	bad := config("", with(noise("b", 10), "TOKEN", "wrong"))
	odd := 0
	r, _ := run(t, Options{}, good, bad, func(s *manifest.Set) []verdict.Failure {
		alone := variable(s, "TOKEN") == "wrong" && !strings.Contains(s.YAML(), "value: b")
		if alone && odd == 0 {
			odd++
			return []verdict.Failure{crash("fatal: database timeout")}
		}
		return when(variable(s, "TOKEN") == "wrong", crash("error: TOKEN is not valid"))
	})
	wantCauses(t, r, []string{"containers[web].env[TOKEN].value"})
	if odd != 1 {
		t.Error("the change was never tried alone")
	}
}

func TestBadConfigThatWorksHere(t *testing.T) {
	good := config("", map[string]string{"A": "1"})
	bad := strings.Replace(config("", map[string]string{"A": "2"}), "replicas: 1", "replicas: 5", 1) +
		"\n---\n{apiVersion: monitoring.coreos.com/v1, kind: ServiceMonitor, metadata: {name: web}}"
	r, _ := run(t, Options{}, good, bad, func(*manifest.Set) []verdict.Failure { return nil })
	if r.Status != BadWorks || r.Runs != 2 {
		t.Errorf("status = %s after %d runs", r.Status, r.Runs)
	}
	if got := paths(r.Untestable); !slices.Equal(got, []string{"spec.replicas", "ServiceMonitor/web"}) {
		t.Errorf("untestable = %q", got)
	}
	if r.Differences != 3 {
		t.Errorf("differences = %d", r.Differences)
	}
}

func TestGoodConfigThatFailsEndsTheSearch(t *testing.T) {
	r, _ := run(t, Options{}, config("", map[string]string{"A": "1"}), config("", map[string]string{"A": "2"}),
		func(*manifest.Set) []verdict.Failure { return []verdict.Failure{crash("no database")} })
	if r.Status != GoodFails || r.Runs != 1 || r.Symptom == nil || r.Symptom.Class != verdict.Crash {
		t.Errorf("report = %+v", r)
	}
}

func TestNothingToDo(t *testing.T) {
	same := config("", map[string]string{"A": "1"})
	never := func(*manifest.Set) []verdict.Failure { t.Error("an experiment was run"); return nil }
	if r, _ := run(t, Options{}, same, same, never); r.Status != Identical {
		t.Errorf("status = %s", r.Status)
	}
	if r, _ := run(t, Options{}, same, strings.Replace(same, "replicas: 1", "replicas: 3", 1), never); r.Status != Untestable || len(r.Untestable) != 1 {
		t.Errorf("status = %s, untestable = %v", r.Status, r.Untestable)
	}
}

func TestObjectsRefusedOnBothSidesDoNotMatter(t *testing.T) {
	old := "{apiVersion: policy/v1beta1, kind: PodSecurityPolicy, metadata: {name: old}}"
	r, _ := run(t, Options{}, config("", map[string]string{"A": "1"}, old), config("", map[string]string{"A": "2"}, old),
		func(s *manifest.Set) []verdict.Failure {
			refused := verdict.Failure{Class: verdict.Rejected, Workload: "PodSecurityPolicy/old", Message: "no such kind"}
			return append([]verdict.Failure{refused}, when(variable(s, "A") == "2", crash("error a"))...)
		})
	wantCauses(t, r, []string{"containers[web].env[A].value"})
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "PodSecurityPolicy/old") }) {
		t.Errorf("notes = %q", r.Notes)
	}
}

func TestStopsWhenItRunsOutOfTries(t *testing.T) {
	r, _ := run(t, Options{MaxRuns: 6}, config("", noise("a", 60)), config("", noise("b", 60)), func(s *manifest.Set) []verdict.Failure {
		return when(variable(s, "NOISE_41") == "b", crash("something obscure"))
	})
	if r.Status != Stopped || len(r.Suspects) == 0 || len(r.Suspects) >= 60 || r.Runs != 6 {
		t.Fatalf("status = %s, %d suspects after %d runs", r.Status, len(r.Suspects), r.Runs)
	}
	if !slices.Contains(paths(r.Suspects), "containers[web].env[NOISE_41].value") {
		t.Errorf("the culprit is not among the suspects: %q", paths(r.Suspects))
	}
}

// If the bad config runs for a while before it breaks, the good config has to show that it
// lasts at least as long.
func TestGoodConfigMustLastLongEnough(t *testing.T) {
	runner := &scripted{wasUp: true, behave: func(s *manifest.Set) []verdict.Failure {
		return when(variable(s, "A") == "2", crash("error a"))
	}}
	e := &Engine{Runner: slowFailure{runner}, Knows: func(manifest.Key) bool { return true }}
	r, err := e.Find(t.Context(), parse(t, config("", map[string]string{"A": "1"})), parse(t, config("", map[string]string{"A": "2"})))
	if err != nil {
		t.Fatal(err)
	}
	wantCauses(t, r, []string{"containers[web].env[A].value"})
	if again := runner.plans[2]; again.MustLast < 20*time.Second {
		t.Errorf("the good config was not run again for longer: %+v", again)
	}
}

// slowFailure makes every failure show up after 20 seconds.
type slowFailure struct{ *scripted }

func (s slowFailure) Run(ctx context.Context, config *manifest.Set, plan trial.Plan) (trial.Result, error) {
	r, err := s.scripted.Run(ctx, config, plan)
	if !r.Healthy {
		r.FailedAfter = 20 * time.Second
	}
	return r, err
}

func hasFolder(s *manifest.Set, folder string) bool {
	return slices.ContainsFunc(manifest.Maps(web(s), "volumeMounts"), func(m map[string]any) bool { return m["mountPath"] == folder })
}

// readOnlyApp writes to /tmp and /run and fails when it cannot.
func readOnlyApp(s *manifest.Set) []verdict.Failure {
	if manifest.At(web(s), "securityContext", "readOnlyRootFilesystem") != true {
		return nil
	}
	for _, folder := range []string{"/tmp", "/run"} {
		if !hasFolder(s, folder) {
			return []verdict.Failure{crash("OSError: Read-only file system: '" + folder + "/app.pid'")}
		}
	}
	return nil
}

func TestFixKeepsTheProtection(t *testing.T) {
	r, _ := run(t, Options{Fix: true}, config("", noise("a", 5)), config("securityContext: {readOnlyRootFilesystem: true}", noise("b", 5)), readOnlyApp)
	wantCauses(t, r, []string{"containers[web].securityContext.readOnlyRootFilesystem"})
	fixes := r.Causes[0].Fixes
	if len(fixes) != 2 {
		t.Fatalf("%d fixes, want 2", len(fixes))
	}
	best, undo := fixes[0], fixes[1]
	if !best.Works || best.Undo || best.Title != "Keep the filesystem read-only, but make /tmp and /run writable" || len(best.Weaker) > 0 {
		t.Errorf("best fix = %+v", best)
	}
	if !undo.Works || !undo.Undo || len(undo.Weaker) != 1 {
		t.Errorf("undo = %+v", undo)
	}
	if r.Fixed == nil || len(readOnlyApp(r.Fixed)) > 0 || manifest.At(web(r.Fixed), "securityContext", "readOnlyRootFilesystem") != true {
		t.Error("the fixed config does not work or lost its protection")
	}
	if variable(r.Fixed, "NOISE_01") != "b" {
		t.Error("the fixed config is not based on the bad one")
	}
}

func TestFixesForSeveralCausesEndUpInOneConfig(t *testing.T) {
	behave := func(s *manifest.Set) []verdict.Failure {
		if limit := manifest.Text(web(s), "resources", "limits", "memory"); limit == "32Mi" {
			return []verdict.Failure{{Class: verdict.OutOfMemory, Workload: "Deployment/web", Container: "web"}}
		}
		return readOnlyApp(s)
	}
	r, _ := run(t, Options{Fix: true},
		config("resources: {limits: {memory: 512Mi}}", nil),
		config("resources: {limits: {memory: 32Mi}}, securityContext: {readOnlyRootFilesystem: true}", nil), behave)
	wantCauses(t, r, []string{"containers[web].resources.limits.memory"}, []string{"containers[web].securityContext.readOnlyRootFilesystem"})
	if r.Fixed == nil || len(behave(r.Fixed)) > 0 {
		t.Fatal("the fixed config does not work")
	}
	if !hasFolder(r.Fixed, "/tmp") || manifest.Text(web(r.Fixed), "resources", "limits", "memory") == "32Mi" {
		t.Error("one of the fixes is missing")
	}
}

// The fixed config is what the user puts in production, not what ran on the laptop.
func TestFixedConfigKeepsProductionSettings(t *testing.T) {
	good := config("", map[string]string{"A": "1"})
	bad := strings.Replace(config("", map[string]string{"A": "2"}), "replicas: 1", "replicas: 9", 1)
	r, _ := run(t, Options{Fix: true}, good, bad, func(s *manifest.Set) []verdict.Failure {
		return when(variable(s, "A") == "2", crash("error a"))
	})
	wantCauses(t, r, []string{"containers[web].env[A].value"})
	if got := manifest.At(r.Fixed.Objects[0].Body, "spec", "replicas"); got != int64(9) {
		t.Errorf("replicas = %v, want the 9 of the bad config", got)
	}
}

// A fix that leaves the problem as it is should not take long to be dismissed.
func TestFixesAreTestedAgainstTheSymptom(t *testing.T) {
	_, runner := run(t, Options{Fix: true}, config("", nil), config("securityContext: {readOnlyRootFilesystem: true}", nil), readOnlyApp)
	for _, plan := range runner.plans[len(runner.plans)-2:] {
		if plan.Target == nil || plan.Target.Class != verdict.Crash || plan.Exits != 2 {
			t.Errorf("plan = %+v", plan)
		}
	}
}

func TestRunningOutOfTriesWhileFixingIsNoted(t *testing.T) {
	r, _ := run(t, Options{Fix: true, MaxRuns: 3}, config("", nil), config("securityContext: {readOnlyRootFilesystem: true}", nil), readOnlyApp)
	if r.Status != Found || !r.Interrupted || r.Fixed != nil {
		t.Errorf("status = %s, interrupted = %v", r.Status, r.Interrupted)
	}
	r, _ = run(t, Options{Fix: true}, config("", nil), config("securityContext: {readOnlyRootFilesystem: true}", nil), readOnlyApp)
	if r.Interrupted {
		t.Error("a complete search is called interrupted")
	}
}

func TestMakeUpIsMentioned(t *testing.T) {
	secret := ", envFrom: [{secretRef: {name: vault}}]"
	good := strings.Replace(config("", map[string]string{"A": "1"}), "image: web:1", "image: web:1"+secret, 1)
	r, _ := run(t, Options{}, good, strings.Replace(good, `"1"`, `"2"`, 1), func(*manifest.Set) []verdict.Failure { return nil })
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "Secret/vault") }) {
		t.Errorf("notes = %q", r.Notes)
	}
}

func TestProgressIsReported(t *testing.T) {
	var steps []Step
	e := &Engine{
		Runner: &scripted{behave: func(s *manifest.Set) []verdict.Failure { return when(variable(s, "A") == "2", crash("error a")) }},
		Knows:  func(manifest.Key) bool { return true },
		OnStep: func(s Step) { steps = append(steps, s) },
	}
	if _, err := e.Find(t.Context(), parse(t, config("", map[string]string{"A": "1", "B": "1"})), parse(t, config("", map[string]string{"A": "2", "B": "2"}))); err != nil {
		t.Fatal(err)
	}
	if len(steps) < 6 || steps[0].Phase != PhaseGood || steps[0].Done || !steps[1].Done || steps[1].Outcome != Works || steps[3].Outcome != Fails {
		t.Errorf("steps = %+v", steps)
	}
	// One change can be named, which says more than a number.
	if got := steps[4].Describe(); got != "the good config with 1 change: containers[web].env[A].value" {
		t.Errorf("description = %q", got)
	}
	if got := (Step{Phase: PhaseSearch, Trying: 3}).Describe(); got != "the good config with 3 changes" {
		t.Errorf("description = %q", got)
	}
}

// A liveness probe only strikes after a while. Until then a bad config looks fine.
func TestBadConfigIsWatchedUntilItsProbesHaveStruck(t *testing.T) {
	probe := "livenessProbe: {httpGet: {port: 80}, initialDelaySeconds: 20, periodSeconds: 5, failureThreshold: 4}"
	_, runner := run(t, Options{Timeout: 5 * time.Minute}, config("", nil), config(probe, nil), func(*manifest.Set) []verdict.Failure { return nil })
	if got := runner.plans[1].MustLast; got < 40*time.Second || got > 60*time.Second {
		t.Errorf("the bad config is watched for %s", got)
	}
	_, runner = run(t, Options{Watch: 90 * time.Second}, config("", nil), config("tty: true", nil), func(*manifest.Set) []verdict.Failure { return nil })
	if got := runner.plans[1].MustLast; got != 90*time.Second {
		t.Errorf("the bad config is watched for %s, not for as long as asked", got)
	}
}

// Agents bring their own ideas. They are tested in the same way, after the search or without it.
func TestTryJudgesAnIdeaFromOutside(t *testing.T) {
	good := parse(t, config("", map[string]string{"A": "1"}))
	bad := parse(t, config("securityContext: {readOnlyRootFilesystem: true}", map[string]string{"A": "2"}))
	runner := &scripted{behave: readOnlyApp}
	session := (&Engine{Runner: runner, Knows: func(manifest.Key) bool { return true }}).Start(good, bad)

	idea := parse(t, config("securityContext: {readOnlyRootFilesystem: true}, volumeMounts: [{name: a, mountPath: /tmp}, {name: b, mountPath: /run}]", map[string]string{"A": "2"}))
	tried, err := session.Try(t.Context(), "mount /tmp and /run", idea)
	if err != nil || !tried.Works || len(tried.Weaker) > 0 || tried.Lines == 0 || len(runner.plans) != 3 {
		t.Errorf("tried = %+v, %v after %d runs", tried, err, len(runner.plans))
	}
	tried, err = session.Try(t.Context(), "only /tmp", parse(t, config("securityContext: {readOnlyRootFilesystem: true}, volumeMounts: [{name: a, mountPath: /tmp}]", nil)))
	if err != nil || tried.Works || tried.Failure == nil || !strings.Contains(tried.Failure.Log[0], "/run") {
		t.Errorf("tried = %+v, %v", tried, err)
	}
	tried, err = session.Try(t.Context(), "privileged", parse(t, config("securityContext: {privileged: true}", nil)))
	if err != nil || tried.Refused == nil || tried.Works {
		t.Errorf("a privileged container was accepted: %+v, %v", tried, err)
	}
}

func TestTryNeedsAConfigThatIsBroken(t *testing.T) {
	good, bad := parse(t, config("", map[string]string{"A": "1"})), parse(t, config("", map[string]string{"A": "2"}))
	session := (&Engine{Runner: &scripted{behave: func(*manifest.Set) []verdict.Failure { return nil }}, Knows: func(manifest.Key) bool { return true }}).Start(good, bad)
	_, err := session.Try(t.Context(), "idea", bad)
	var untestable NotTestable
	if !errors.As(err, &untestable) || untestable.Status != BadWorks || !strings.Contains(err.Error(), "works") {
		t.Errorf("err = %v", err)
	}
}

func TestTryKeepsSayingThatTheGoodConfigFails(t *testing.T) {
	good, bad := parse(t, config("", map[string]string{"A": "1"})), parse(t, config("", map[string]string{"A": "2"}))
	session := (&Engine{Runner: &scripted{behave: func(*manifest.Set) []verdict.Failure { return []verdict.Failure{crash("no database")} }}, Knows: func(manifest.Key) bool { return true }}).Start(good, bad)
	for range 2 {
		_, err := session.Try(t.Context(), "idea", good)
		var untestable NotTestable
		if !errors.As(err, &untestable) || untestable.Status != GoodFails {
			t.Errorf("err = %v", err)
		}
	}
}

func TestInterruptedSearchKeepsWhatItKnows(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	runner := &scripted{}
	runner.behave = func(s *manifest.Set) []verdict.Failure {
		if len(runner.plans) == 5 {
			cancel()
		}
		return when(variable(s, "NOISE_41") == "b", crash("something obscure"))
	}
	e := &Engine{Runner: runner, Knows: func(manifest.Key) bool { return true }}
	r, err := e.Find(ctx, parse(t, config("", noise("a", 60))), parse(t, config("", noise("b", 60))))
	if err != nil || r.Status != Stopped || len(r.Suspects) == 0 || len(r.Suspects) >= 60 {
		t.Errorf("status = %s, %d suspects, %v", r.Status, len(r.Suspects), err)
	}
}

// Whatever breaks the app, and however many other changes there are, the search has to end
// with exactly the changes that matter.
func TestFindsRandomCauses(t *testing.T) {
	const rounds = 150
	total := 0
	for seed := range int64(rounds) {
		rng := rand.New(rand.NewSource(seed))
		size := 2 + rng.Intn(60)
		// Up to three independent causes, each made of one to three changes.
		names := rng.Perm(size)
		var causes [][]string
		for range 1 + rng.Intn(3) {
			var cause []string
			for range 1 + rng.Intn(3) {
				if len(names) > 0 {
					cause = append(cause, fmt.Sprintf("NOISE_%02d", names[0]))
					names = names[1:]
				}
			}
			if len(cause) > 0 {
				slices.Sort(cause)
				causes = append(causes, cause)
			}
		}
		broken := func(s *manifest.Set) []verdict.Failure {
			for i, cause := range causes {
				if !slices.ContainsFunc(cause, func(name string) bool { return variable(s, name) != "b" }) {
					return []verdict.Failure{crash(fmt.Sprintf("error: subsystem %s broke", string(rune('a'+i))+"-part"))}
				}
			}
			return nil
		}
		r, runner := run(t, Options{}, config("", noise("a", size)), config("", noise("b", size)), broken)
		var got, want []string
		for _, cause := range r.Causes {
			var found []string
			for _, change := range cause.Changes {
				found = append(found, change.Path.Item("env"))
			}
			got = append(got, strings.Join(found, "+"))
		}
		for _, cause := range causes {
			want = append(want, strings.Join(cause, "+"))
		}
		slices.Sort(got)
		slices.Sort(want)
		if r.Status != Found || !slices.Equal(got, want) {
			t.Fatalf("seed %d: status %s, found %q, want %q", seed, r.Status, got, want)
		}
		total += len(runner.plans)
	}
	t.Logf("%.1f experiments on average", float64(total)/rounds)
}
