package trial

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

// phase is what the simulated app looks like from a moment on.
type phase struct {
	from  time.Duration
	state string
}

// simulated is a cluster that plays back phases. Time is simulated too, by synctest.
type simulated struct {
	t        *testing.T
	phases   []phase
	applied  verdict.Applied
	log      string
	refusing bool          // whether services refuse connections
	delay    time.Duration // how long the API server takes to answer
	dialing  time.Duration // how long it takes to find out that a service refuses

	started time.Time
	resets  int
}

func (s *simulated) Reset(context.Context) error {
	s.resets++
	return nil
}

func (s *simulated) Apply(context.Context, *manifest.Set) (verdict.Applied, error) {
	if s.resets == 0 {
		s.t.Error("Apply without Reset")
	}
	s.started = time.Now()
	return s.applied, nil
}

func (s *simulated) State(context.Context) (verdict.State, error) {
	time.Sleep(s.delay)
	var state verdict.State
	for _, p := range s.phases {
		if time.Since(s.started) >= p.from {
			state = verdict.State{}
			if err := yaml.UnmarshalStrict([]byte(p.state), &state); err != nil {
				s.t.Fatalf("fixture: %v\n%s", err, p.state)
			}
		}
	}
	return state, nil
}

func (s *simulated) Log(context.Context, verdict.Source) (string, error) { return s.log, nil }

func (s *simulated) Refuses(context.Context, string, string, int32) (bool, error) {
	time.Sleep(s.dialing)
	return s.refusing, nil
}

func pod(status string) string {
	return "pods: [{metadata: {name: app, namespace: shop, uid: p1}, spec: {containers: [{name: app}]}, status: {" + status + "}}]\n"
}

func container(ready bool, state string) string {
	is := "False"
	if ready {
		is = "True"
	}
	return pod(`phase: Running, conditions: [{type: Ready, status: "` + is + `"}], containerStatuses: [{name: app, restartCount: 0, state: {` + state + `}}]`)
}

var (
	starting = container(false, "waiting: {reason: ContainerCreating}")
	notReady = container(false, "running: {}")
	up       = container(true, "running: {}")
	crashed  = container(false, "terminated: {exitCode: 1, reason: Error}")
	noKey    = container(false, `waiting: {reason: CreateContainerConfigError, message: "couldn't find key a in Secret shop/b"}`)
	noImage  = container(false, `waiting: {reason: ErrImagePull, message: "registry timeout"}`)
)

func app(t *testing.T) *manifest.Set { return appWith(t, "") }

func appWith(t *testing.T, probes string) *manifest.Set {
	set, err := manifest.Parse(strings.NewReader("{apiVersion: v1, kind: Pod, metadata: {name: app, namespace: shop}, spec: {containers: [{name: app, "+probes+"}]}}"), "test")
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// run plays the phases in simulated time and returns the result and how long it took.
func run(t *testing.T, cluster *simulated, plan Plan) (result Result, took time.Duration) {
	return runApp(t, app(t), cluster, plan)
}

func runApp(t *testing.T, app *manifest.Set, cluster *simulated, plan Plan) (result Result, took time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		cluster.t = t
		if plan.Timeout == 0 {
			plan.Timeout = 3 * time.Minute
		}
		began := time.Now()
		var err error
		result, err = (&Runner{Cluster: cluster}).Run(t.Context(), app, plan)
		if err != nil {
			t.Fatal(err)
		}
		took = time.Since(began)
	})
	return result, took
}

func wantFailure(t *testing.T, r Result, class verdict.Class) verdict.Failure {
	t.Helper()
	if r.Healthy || len(r.Failures) == 0 || r.Failures[0].Class != class {
		t.Fatalf("result = %+v, want a %s failure", r, class)
	}
	return r.Failures[0]
}

func between(t *testing.T, took, low, high time.Duration) {
	t.Helper()
	if took < low || took > high {
		t.Errorf("took %s, want between %s and %s", took, low, high)
	}
}

func TestAppThatComesUpIsHealthy(t *testing.T) {
	r, took := run(t, &simulated{phases: []phase{{0, starting}, {3 * time.Second, up}}}, Plan{})
	if !r.Healthy {
		t.Fatalf("result = %+v", r)
	}
	between(t, r.ReadyAfter, 3*time.Second, 4*time.Second)
	between(t, took, 5*time.Second, 7*time.Second)
}

func TestCrashIsReportedAtOnceWithItsLog(t *testing.T) {
	r, took := run(t, &simulated{phases: []phase{{0, starting}, {time.Second, crashed}}, log: "starting\nOSError: read-only\n"}, Plan{ReadyAfter: 2 * time.Second})
	f := wantFailure(t, r, verdict.Crash)
	if len(f.Log) != 2 || f.Log[1] != "OSError: read-only" {
		t.Errorf("log = %q", f.Log)
	}
	between(t, took, time.Second, 3*time.Second)
}

// If the bad config needs 5 seconds to break, 2 good seconds prove nothing.
func TestAppMustLastAsLongAsTheBadOneDid(t *testing.T) {
	phases := []phase{{0, up}, {5 * time.Second, crashed}}
	r, _ := run(t, &simulated{phases: phases}, Plan{ReadyAfter: time.Second, MustLast: 7 * time.Second})
	wantFailure(t, r, verdict.Crash)
	if !r.WasUp {
		t.Error("the result does not say that the app was up before it failed")
	}
	r, took := run(t, &simulated{phases: phases[:1]}, Plan{ReadyAfter: time.Second, MustLast: 7 * time.Second})
	if !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	between(t, took, 7*time.Second, 9*time.Second)
}

func TestStopsAsSoonAsTheTargetShowsUp(t *testing.T) {
	target := verdict.Failure{Class: verdict.Crash, Workload: "Pod/app", Container: "app", ExitCode: 1}
	r, took := run(t, &simulated{phases: []phase{{0, noKey}, {6 * time.Second, crashed}}}, Plan{Target: &target, TargetAfter: 5 * time.Second})
	if f := wantFailure(t, r, verdict.Crash); !verdict.Same(f, target) {
		t.Errorf("failure = %+v", f)
	}
	between(t, took, 6*time.Second, 7*time.Second)
}

func TestAnotherFailureEndsTheWaitWhenTheTargetIsOverdue(t *testing.T) {
	target := verdict.Failure{Class: verdict.OutOfMemory, Workload: "Pod/app", Container: "app"}
	r, took := run(t, &simulated{phases: []phase{{0, noKey}}}, Plan{Target: &target, TargetAfter: 4 * time.Second})
	wantFailure(t, r, verdict.Config)
	between(t, took, 6*time.Second, 10*time.Second)
}

func TestNotReadyIsJudgedByHowFastTheGoodConfigWas(t *testing.T) {
	r, took := run(t, &simulated{phases: []phase{{0, notReady}}}, Plan{ReadyAfter: 2 * time.Second})
	wantFailure(t, r, verdict.Readiness)
	between(t, took, 10*time.Second, 14*time.Second)
}

func TestFirstRunGetsTheWholeTimeout(t *testing.T) {
	r, took := run(t, &simulated{phases: []phase{{0, notReady}}}, Plan{Timeout: time.Minute})
	wantFailure(t, r, verdict.Readiness)
	between(t, took, time.Minute, 62*time.Second)
}

// A big image must not make a good config look slow or stuck.
func TestPullingImagesDoesNotCount(t *testing.T) {
	event := func(reason, message string) string {
		return "- {type: Normal, reason: " + reason + ", message: " + message + ", involvedObject: {kind: Pod, name: app, uid: p1}}\n"
	}
	r, _ := run(t, &simulated{phases: []phase{
		{0, starting + "events:\n" + event("Pulling", "Pulling image app")},
		{90 * time.Second, starting + "events:\n" + event("Pulling", "Pulling image app") + event("Pulled", "Successfully pulled image app")},
		{92 * time.Second, up},
	}}, Plan{ReadyAfter: 2 * time.Second})
	if !r.Healthy {
		t.Fatalf("result = %+v", r)
	}
	between(t, r.ReadyAfter, time.Second, 4*time.Second)
}

func TestShortTroubleIsForgiven(t *testing.T) {
	r, _ := run(t, &simulated{phases: []phase{{0, noImage}, {2 * time.Second, starting}, {4 * time.Second, up}}}, Plan{})
	if !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	r, _ = run(t, &simulated{phases: []phase{{0, noImage}}}, Plan{})
	wantFailure(t, r, verdict.Image)
}

func TestRefusedObjects(t *testing.T) {
	service := manifest.Key{Kind: "Service", Namespace: "shop", Name: "web"}
	cluster := func() *simulated {
		return &simulated{
			phases:  []phase{{0, up}},
			applied: verdict.Applied{Rejections: []verdict.Rejection{{Object: service, Message: "invalid port"}}},
		}
	}
	r, took := run(t, cluster(), Plan{})
	if f := wantFailure(t, r, verdict.Rejected); f.Workload != "Service/web" || f.Message != "invalid port" {
		t.Errorf("failure = %+v", f)
	}
	between(t, took, 0, time.Second)

	r, _ = run(t, cluster(), Plan{Normal: verdict.Normal{Rejected: map[manifest.Key]bool{service: true}}})
	if !r.Healthy {
		t.Errorf("an object that the good config cannot create either fails the app: %+v", r)
	}
}

const (
	service   = "services: [{metadata: {name: web, namespace: shop}, spec: {selector: {app: web}, ports: [{port: 80, protocol: TCP}]}}]\n"
	endpoints = "slices: [{metadata: {name: web-1, namespace: shop, labels: {kubernetes.io/service-name: web}}, addressType: IPv4, endpoints: [{addresses: [10.0.0.1]}]}]\n"
)

func TestServiceThatLeadsNowhere(t *testing.T) {
	r, _ := run(t, &simulated{phases: []phase{{0, up + service}}}, Plan{ReadyAfter: time.Second})
	if f := wantFailure(t, r, verdict.Unreachable); !strings.Contains(f.Message, "selector") {
		t.Errorf("failure = %+v", f)
	}
	r, _ = run(t, &simulated{phases: []phase{{0, up + service + endpoints}}, refusing: true}, Plan{ReadyAfter: time.Second})
	if f := wantFailure(t, r, verdict.Unreachable); !strings.Contains(f.Message, "port 80") {
		t.Errorf("failure = %+v", f)
	}
	r, _ = run(t, &simulated{phases: []phase{{0, up + service + endpoints}}}, Plan{ReadyAfter: time.Second})
	if !r.Healthy {
		t.Errorf("result = %+v", r)
	}
}

// A service that leads nowhere does so from the start. Waiting for longer does not change it,
// and it must not make every later experiment longer.
func TestDeadServiceIsNoticedEarly(t *testing.T) {
	long := Plan{ReadyAfter: 2 * time.Second, MustLast: 40 * time.Second}
	r, took := run(t, &simulated{phases: []phase{{0, starting + service}, {2 * time.Second, up + service}}}, long)
	wantFailure(t, r, verdict.Unreachable)
	between(t, took, 6*time.Second, 10*time.Second)
	between(t, r.FailedAfter, 2*time.Second, 5*time.Second)

	// Endpoints come a moment after the pods.
	r, _ = run(t, &simulated{phases: []phase{{0, up + service}, {5 * time.Second, up + service + endpoints}}}, long)
	if !r.Healthy || r.Lasted < 40*time.Second {
		t.Errorf("result = %+v", r)
	}
	// A service can also lose its pods later on.
	r, _ = run(t, &simulated{phases: []phase{{0, up + service + endpoints}, {20 * time.Second, up + service}}}, long)
	wantFailure(t, r, verdict.Unreachable)
	between(t, r.FailedAfter, 20*time.Second, 23*time.Second)
}

// Only a slow cluster gets more time. A check that takes long has used the time that it took.
func TestSlowChecksCountInFull(t *testing.T) {
	r, took := run(t, &simulated{phases: []phase{{0, up + service + endpoints}}, refusing: true, dialing: 3 * time.Second}, Plan{ReadyAfter: time.Second})
	wantFailure(t, r, verdict.Unreachable)
	between(t, took, 6*time.Second, 14*time.Second)
}

// Some services point to things that are not part of the files. The first run of the good
// config learns which ones.
func TestDeadServicesOfTheGoodConfigAreNormal(t *testing.T) {
	first, _ := run(t, &simulated{phases: []phase{{0, up + service}}}, Plan{})
	if !first.Healthy || !first.Normal().Services["Service/web"] {
		t.Fatalf("result = %+v", first)
	}
	r, _ := run(t, &simulated{phases: []phase{{0, up + service}}}, Plan{ReadyAfter: time.Second, Normal: first.Normal()})
	if !r.Healthy {
		t.Errorf("result = %+v", r)
	}
}

func TestOwnCheckDecides(t *testing.T) {
	for command, healthy := range map[string]bool{"exit 0": true, "echo no answer from shop; exit 1": false} {
		cluster := &simulated{t: t, phases: []phase{{0, up}}}
		runner := &Runner{Cluster: cluster, Check: command, settle: 10 * time.Millisecond}
		r, err := runner.Run(t.Context(), app(t), Plan{Timeout: 700 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		if r.Healthy != healthy {
			t.Errorf("%q: result = %+v", command, r)
		}
		if !healthy {
			if f := wantFailure(t, r, verdict.Check); f.Message != "no answer from shop" {
				t.Errorf("message = %q", f.Message)
			}
		}
	}
}

// A probe with a long delay makes the app slower to become ready than the good config was.
// That is what the probe is for, and no failure.
func TestProbesThatWaitAreGivenTheirTime(t *testing.T) {
	for _, probes := range []string{
		"readinessProbe: {initialDelaySeconds: 40}",
		"startupProbe: {periodSeconds: 5, failureThreshold: 10}, readinessProbe: {}",
	} {
		cluster := &simulated{phases: []phase{{0, notReady}, {45 * time.Second, up}}}
		r, took := runApp(t, appWith(t, probes), cluster, Plan{ReadyAfter: 2 * time.Second})
		if !r.Healthy {
			t.Errorf("%s: result = %+v after %s", probes, r, took)
		}
	}
	// Even when it is longer than the timeout, because then it cannot be ready any earlier.
	cluster := &simulated{phases: []phase{{0, notReady}, {245 * time.Second, up}}}
	if r, took := runApp(t, appWith(t, "readinessProbe: {initialDelaySeconds: 240}"), cluster, Plan{ReadyAfter: 2 * time.Second, Timeout: time.Minute}); !r.Healthy {
		t.Errorf("result = %+v after %s", r, took)
	}
	r, took := run(t, &simulated{phases: []phase{{0, notReady}}}, Plan{ReadyAfter: 2 * time.Second})
	wantFailure(t, r, verdict.Readiness)
	between(t, took, 10*time.Second, 16*time.Second)
}

func TestStrikeTime(t *testing.T) {
	for probes, want := range map[string]time.Duration{
		"":                   0,
		"readinessProbe: {}": 0,
		"livenessProbe: {}":  31 * time.Second,
		"livenessProbe: {initialDelaySeconds: 20, periodSeconds: 5, failureThreshold: 4, timeoutSeconds: 3}":             43 * time.Second,
		"livenessProbe: {periodSeconds: 1, failureThreshold: 1}, startupProbe: {periodSeconds: 2, failureThreshold: 30}": 62 * time.Second,
	} {
		if got := StrikeTime(appWith(t, probes)); got != want {
			t.Errorf("%q: %s, want %s", probes, got, want)
		}
	}
}

func again(count int, ready bool, state string) string {
	return strings.Replace(container(ready, state), "restartCount: 0", fmt.Sprintf("restartCount: %d, lastState: {terminated: {exitCode: 1, reason: Error}}", count), 1)
}

// An app that starts before its database often needs a second try. That is nothing special when
// the good config does it, and nothing to blame the bad one for.
func TestOneCrashIsNotTheEnd(t *testing.T) {
	recovers := []phase{{0, starting}, {time.Second, crashed}, {11 * time.Second, again(1, true, "running: {}")}}
	r, _ := run(t, &simulated{phases: recovers, log: "waiting for redis"}, Plan{})
	if !r.Healthy || r.Normal().Restarts["Pod/app/app"] != 1 {
		t.Errorf("good config: result = %+v, restarts = %v", r, r.Normal().Restarts)
	}
	r, _ = run(t, &simulated{phases: recovers, log: "waiting for redis"}, Plan{ReadyAfter: 5 * time.Second, Exits: 2})
	if !r.Healthy {
		t.Errorf("bad config: result = %+v", r)
	}

	loops := slices.Concat(recovers, []phase{
		{12 * time.Second, again(1, false, "terminated: {exitCode: 1, reason: Error}")},
		{32 * time.Second, again(2, false, "running: {}")},
		{33 * time.Second, again(2, false, "terminated: {exitCode: 1, reason: Error}")},
	})
	r, took := run(t, &simulated{phases: loops, log: "fatal: no config"}, Plan{ReadyAfter: 5 * time.Second, Exits: 2})
	wantFailure(t, r, verdict.Crash)
	between(t, took, 12*time.Second, 14*time.Second)
	between(t, r.FailedAfter, time.Second, 2*time.Second)
	r, took = run(t, &simulated{phases: loops, log: "fatal: no config"}, Plan{})
	wantFailure(t, r, verdict.Crash)
	between(t, took, 33*time.Second, 35*time.Second)

	// Everywhere else the first crash is enough.
	r, took = run(t, &simulated{phases: loops, log: "fatal: no config"}, Plan{ReadyAfter: 5 * time.Second})
	wantFailure(t, r, verdict.Crash)
	between(t, took, time.Second, 3*time.Second)
}

// Some apps end quickly and are started again without ever being seen as down.
func TestCrashLoopThatIsNeverStable(t *testing.T) {
	var phases []phase
	for i := range 40 {
		phases = append(phases,
			phase{time.Duration(5*i) * time.Second, again(i, false, "running: {}")},
			phase{time.Duration(5*i+4) * time.Second, again(i, false, "terminated: {exitCode: 1, reason: Error}")})
	}
	r, took := run(t, &simulated{phases: phases, log: "fatal: no config"}, Plan{})
	wantFailure(t, r, verdict.Crash)
	between(t, took, 10*time.Second, 20*time.Second)
}

// Without a readiness probe a container counts as ready until it crashes again.
func TestSecondTryHasToLastLongerThanTheFirst(t *testing.T) {
	phases := []phase{{0, up}, {4 * time.Second, crashed}, {14 * time.Second, again(1, true, "running: {}")},
		{18 * time.Second, again(1, false, "terminated: {exitCode: 1, reason: Error}")}}
	r, _ := run(t, &simulated{phases: phases, log: "fatal: no config"}, Plan{ReadyAfter: time.Second, MustLast: 6 * time.Second, Exits: 2})
	wantFailure(t, r, verdict.Crash)
	between(t, r.FailedAfter, 4*time.Second, 5*time.Second)
	r, took := run(t, &simulated{phases: phases[:3], log: "fatal: no config"}, Plan{ReadyAfter: time.Second, MustLast: 6 * time.Second, Exits: 2})
	if !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	between(t, took, 19*time.Second, 22*time.Second)
}

// The check only knows that the answer is wrong. The app has written down why.
func TestFailedCheckComesWithTheErrorsOfTheApp(t *testing.T) {
	cluster := &simulated{t: t, phases: []phase{{0, up}}, log: "listening\nValueError: could not convert string to float: '19%'\ndone\n"}
	runner := &Runner{Cluster: cluster, Check: "echo status 500; exit 1", settle: 10 * time.Millisecond}
	r, err := runner.Run(t.Context(), app(t), Plan{Timeout: 700 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	f := wantFailure(t, r, verdict.Check)
	if want := []string{"ValueError: could not convert string to float: '19%'", "status 500"}; !slices.Equal(f.Log, want) || f.Message != "status 500" {
		t.Errorf("message %q, log %q, want %q", f.Message, f.Log, want)
	}
}

// While looking for one failure, a crash with another reason gets a second try as well. The
// failure itself ends the experiment at once.
func TestOtherCrashIsGivenASecondTryWhileSearching(t *testing.T) {
	target := &verdict.Failure{Class: verdict.Crash, Workload: "Pod/app", Container: "app", ExitCode: 1, Log: []string{"OSError: read-only file system"}}
	plan := Plan{ReadyAfter: time.Second, MustLast: 4 * time.Second, Target: target, TargetAfter: 2 * time.Second, Exits: 2}
	recovers := []phase{{0, starting}, {time.Second, crashed}, {11 * time.Second, again(1, true, "running: {}")}}
	r, _ := run(t, &simulated{phases: recovers, log: "host not found in upstream api"}, plan)
	if !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	r, took := run(t, &simulated{phases: recovers, log: "OSError: read-only file system"}, plan)
	wantFailure(t, r, verdict.Crash)
	between(t, took, time.Second, 2*time.Second)
}

// A laptop that runs out of memory gets ten times slower, and that is not the app's fault.
func TestSlowMachineIsNotTakenForABrokenApp(t *testing.T) {
	plan := Plan{ReadyAfter: 2 * time.Second, Exits: 2}
	slow := []phase{{0, starting}, {20 * time.Second, notReady}, {50 * time.Second, up}}
	if r, _ := run(t, &simulated{phases: slow, delay: 4 * time.Second}, plan); !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	// On a fast machine the same app is too slow.
	r, _ := run(t, &simulated{phases: slow}, plan)
	wantFailure(t, r, verdict.Readiness)
}

// When nothing says what is wrong, it may just take longer.
func TestStandstillWithoutAReasonGetsMoreTime(t *testing.T) {
	plan := Plan{ReadyAfter: 2 * time.Second, Timeout: 90 * time.Second}
	if r, _ := run(t, &simulated{phases: []phase{{0, starting}, {60 * time.Second, up}}}, plan); !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	r, took := run(t, &simulated{phases: []phase{{0, starting}}}, plan)
	stuck := wantFailure(t, r, verdict.Stuck)
	between(t, took, 90*time.Second, 95*time.Second)

	plan.Target, plan.TargetAfter = &stuck, r.FailedAfter
	if r, _ := run(t, &simulated{phases: []phase{{0, starting}, {60 * time.Second, up}}}, plan); !r.Healthy {
		t.Errorf("result = %+v", r)
	}
	r, _ = run(t, &simulated{phases: []phase{{0, starting}}}, plan)
	wantFailure(t, r, verdict.Stuck)
}
