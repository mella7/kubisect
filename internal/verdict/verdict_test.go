package verdict

import (
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mella7/kubisect/internal/manifest"
)

func state(t *testing.T, parts ...string) State {
	t.Helper()
	var s State
	for _, part := range parts {
		var piece State
		if err := yaml.UnmarshalStrict([]byte(part), &piece); err != nil {
			t.Fatalf("fixture: %v\n%s", err, part)
		}
		s.Pods = append(s.Pods, piece.Pods...)
		s.Deployments = append(s.Deployments, piece.Deployments...)
		s.ReplicaSets = append(s.ReplicaSets, piece.ReplicaSets...)
		s.StatefulSets = append(s.StatefulSets, piece.StatefulSets...)
		s.DaemonSets = append(s.DaemonSets, piece.DaemonSets...)
		s.Jobs = append(s.Jobs, piece.Jobs...)
		s.Services = append(s.Services, piece.Services...)
		s.Slices = append(s.Slices, piece.Slices...)
		s.Events = append(s.Events, piece.Events...)
	}
	return s
}

var web = []manifest.Key{{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}}

// webOwner is Deployment web with the ReplicaSet between it and its pod.
const webOwner = `
deployments:
- metadata: {name: web, namespace: shop, uid: d1, generation: 1}
  spec: {replicas: 1}
  status: {observedGeneration: 1, replicas: 1, updatedReplicas: 1, unavailableReplicas: 1}
replicaSets:
- metadata: {name: web-1, namespace: shop, uid: r1, ownerReferences: [{kind: Deployment, name: web, uid: d1, controller: true}]}
`

const webReady = `
deployments:
- metadata: {name: web, namespace: shop, uid: d1, generation: 1}
  spec: {replicas: 1}
  status: {observedGeneration: 1, replicas: 1, updatedReplicas: 1, readyReplicas: 1, availableReplicas: 1}
replicaSets:
- metadata: {name: web-1, namespace: shop, uid: r1, ownerReferences: [{kind: Deployment, name: web, uid: d1, controller: true}]}
`

// webPod is the pod of Deployment web with the given status.
func webPod(status string) string {
	return `
pods:
- metadata: {name: web-1-x, namespace: shop, uid: p1, ownerReferences: [{kind: ReplicaSet, name: web-1, uid: r1, controller: true}]}
  spec: {containers: [{name: web}]}
  status:
` + indent(status, "    ")
}

func indent(text, by string) string {
	return by + strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n"+by)
}

const podReady = `
phase: Running
conditions: [{type: Ready, status: "True"}]
containerStatuses: [{name: web, ready: true, started: true, restartCount: 0, state: {running: {}}}]
`

func one(t *testing.T, r Reading) Failure {
	t.Helper()
	if r.Healthy {
		t.Fatal("the app is called healthy")
	}
	if len(r.Failures) != 1 {
		t.Fatalf("failures = %+v, want one", r.Failures)
	}
	return r.Failures[0]
}

func TestRunningAppIsHealthy(t *testing.T) {
	r := Read(state(t, webReady, webPod(podReady)), web, Normal{}, false)
	if !r.Healthy || len(r.Failures) > 0 {
		t.Errorf("reading = %+v", r)
	}
}

func TestStartingAppIsNeitherHealthyNorFailing(t *testing.T) {
	for name, s := range map[string]State{
		"nothing there yet": state(t),
		"no pod yet":        state(t, webOwner),
		"creating": state(t, webOwner, webPod(`
phase: Pending
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: ContainerCreating}}}]`)),
		"not ready yet": state(t, webOwner, webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, started: true, restartCount: 0, state: {running: {}}}]`)),
	} {
		if r := Read(s, web, Normal{}, false); r.Healthy || len(r.Failures) > 0 {
			t.Errorf("%s: reading = %+v", name, r)
		}
	}
}

func TestCrashIsSeenOnTheFirstExit(t *testing.T) {
	r := Read(state(t, webOwner, webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {terminated: {exitCode: 1, reason: Error}}}]`)), web, Normal{}, false)
	f := one(t, r)
	if f.Class != Crash || f.ExitCode != 1 || f.Workload != "Deployment/web" || f.Container != "web" {
		t.Errorf("failure = %+v", f)
	}
	if f.Source != (Source{Namespace: "shop", Pod: "web-1-x", Container: "web"}) {
		t.Errorf("log source = %+v", f.Source)
	}
}

func TestCrashIsSeenWhileWaitingForTheNextTry(t *testing.T) {
	r := Read(state(t, webOwner, webPod(`
phase: Running
containerStatuses:
- name: web
  ready: false
  restartCount: 2
  state: {waiting: {reason: CrashLoopBackOff, message: "back-off 20s restarting failed container"}}
  lastState: {terminated: {exitCode: 3, reason: Error}}`)), web, Normal{}, false)
	if f := one(t, r); f.Class != Crash || f.ExitCode != 3 || f.Source.Previous {
		t.Errorf("failure = %+v", f)
	}
}

// Many apps crash once because their database starts later. When the good config does it too,
// it is normal.
func TestRestartsTheGoodConfigAlsoHasAreNormal(t *testing.T) {
	normal := Normal{Restarts: map[string]int32{"Deployment/web/web": 1}}
	again := webPod(`
phase: Running
conditions: [{type: Ready, status: "True"}]
containerStatuses:
- {name: web, ready: true, started: true, restartCount: 1, state: {running: {}}, lastState: {terminated: {exitCode: 1, reason: Error}}}`)
	if r := Read(state(t, webReady, again), web, normal, false); !r.Healthy || len(r.Failures) > 0 {
		t.Errorf("one restart: reading = %+v", r)
	}
	if r := Read(state(t, webReady, again), web, Normal{}, false); r.Healthy || len(r.Failures) != 1 {
		t.Errorf("an unexpected restart was ignored: %+v", r)
	}
	first := webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {terminated: {exitCode: 1, reason: Error}}}]`)
	if r := Read(state(t, webOwner, first), web, normal, false); len(r.Failures) > 0 {
		t.Errorf("the first exit already counts: %+v", r)
	}
}

func TestRestartsAreCounted(t *testing.T) {
	r := Read(state(t, webReady, webPod(`
phase: Running
containerStatuses: [{name: web, ready: true, started: true, restartCount: 2, state: {running: {}}}]`)), web, Normal{}, false)
	if r.Restarts["Deployment/web/web"] != 2 {
		t.Errorf("restarts = %v", r.Restarts)
	}
}

func TestExitCodeZeroIsAFailureForAServerButNotForAJob(t *testing.T) {
	done := `
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {terminated: {exitCode: 0, reason: Completed}}}]`
	if f := one(t, Read(state(t, webOwner, webPod(done)), web, Normal{}, false)); f.Class != Crash || f.ExitCode != 0 {
		t.Errorf("failure = %+v", f)
	}
	job := []manifest.Key{{Group: "batch", Kind: "Job", Namespace: "shop", Name: "migrate"}}
	complete := state(t, `
jobs:
- metadata: {name: migrate, namespace: shop, uid: j1}
  status: {succeeded: 1, conditions: [{type: Complete, status: "True"}]}
pods:
- metadata: {name: migrate-x, namespace: shop, uid: p2, ownerReferences: [{kind: Job, name: migrate, uid: j1, controller: true}]}
  spec: {restartPolicy: Never, containers: [{name: m}]}
  status: {phase: Succeeded, containerStatuses: [{name: m, ready: false, restartCount: 0, state: {terminated: {exitCode: 0, reason: Completed}}}]}`)
	if r := Read(complete, job, Normal{}, false); !r.Healthy || len(r.Failures) > 0 {
		t.Errorf("complete job: %+v", r)
	}
}

func TestFailedJob(t *testing.T) {
	job := []manifest.Key{{Group: "batch", Kind: "Job", Namespace: "shop", Name: "migrate"}}
	r := Read(state(t, `
jobs:
- metadata: {name: migrate, namespace: shop, uid: j1}
  status: {failed: 1}
pods:
- metadata: {name: migrate-x, namespace: shop, uid: p2, ownerReferences: [{kind: Job, name: migrate, uid: j1, controller: true}]}
  spec: {restartPolicy: Never, containers: [{name: m}]}
  status: {phase: Failed, containerStatuses: [{name: m, ready: false, restartCount: 0, state: {terminated: {exitCode: 2, reason: Error}}}]}`), job, Normal{}, false)
	if f := one(t, r); f.Class != Crash || f.Workload != "Job/migrate" || f.ExitCode != 2 {
		t.Errorf("failure = %+v", f)
	}
}

func TestReasonsForNotStarting(t *testing.T) {
	waiting := func(reason, message string) string {
		return webPod("phase: Pending\ncontainerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: " +
			reason + ", message: '" + strings.ReplaceAll(message, "'", "''") + "'}}}]")
	}
	for _, test := range []struct {
		name, pod string
		class     Class
		message   string
	}{
		{"killed for memory", webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 1, state: {waiting: {reason: CrashLoopBackOff}}, lastState: {terminated: {exitCode: 137, reason: OOMKilled}}}]`),
			OutOfMemory, ""},
		{"missing key", waiting("CreateContainerConfigError", "couldn't find key db_password in Secret shop/db"), Config, "couldn't find key db_password in Secret shop/db"},
		{"no image", waiting("ErrImagePull", "docker.io/library/web:9: not found"), Image, "docker.io/library/web:9: not found"},
		{"no image, again", waiting("ImagePullBackOff", `Back-off pulling image "web:9": ErrImagePull: docker.io/library/web:9: not found`), Image, "docker.io/library/web:9: not found"},
		{"bad image name", waiting("InvalidImageName", `Failed to apply default image tag "web:": couldn't parse image name "web:": invalid reference format`), Image, "invalid reference format"},
		{"image runs as root", waiting("CreateContainerConfigError", `container has runAsNonRoot and image will run as root (pod: "web-1-x_shop(p1)", container: web)`), Start, "image will run as root"},
		{"no such program", webPod(`
phase: Running
containerStatuses:
- name: web
  ready: false
  restartCount: 1
  state: {waiting: {reason: CrashLoopBackOff}}
  lastState: {terminated: {exitCode: 128, reason: StartError, message: 'failed to create containerd task: exec: "serve": executable file not found in $PATH: unknown'}}`),
			Start, `exec: "serve": executable file not found in $PATH`},
		{"no room", webPod(`
phase: Pending
conditions: [{type: PodScheduled, status: "False", reason: Unschedulable, message: "0/1 nodes are available: 1 Insufficient memory."}]`),
			Unschedulable, "0/1 nodes are available: 1 Insufficient memory."},
	} {
		f := one(t, Read(state(t, webOwner, test.pod), web, Normal{}, false))
		if f.Class != test.class || !strings.Contains(f.Message, test.message) {
			t.Errorf("%s: failure = %+v, want class %s and message %q", test.name, f, test.class, test.message)
		}
	}
}

func TestBothPhasesOfAFailedPullAreTheSameFailure(t *testing.T) {
	pull := func(reason, message string) Failure {
		return one(t, Read(state(t, webOwner, webPod(`
phase: Pending
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: `+reason+`, message: '`+message+`'}}}]`)), web, Normal{}, false))
	}
	first := pull("ErrImagePull", `failed to pull and unpack image "docker.io/library/web:9": not found`)
	later := pull("ImagePullBackOff", `Back-off pulling image "web:9": ErrImagePull: failed to pull and unpack image "docker.io/library/web:9": not found`)
	if !Same(first, later) {
		t.Errorf("%q and %q look like two failures", first.Message, later.Message)
	}
}

// The kubelet says this when it has not seen a new object yet. It goes away by itself.
func TestSlowCachesAreNotAFailure(t *testing.T) {
	r := Read(state(t, webOwner, webPod(`
phase: Pending
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: CreateContainerConfigError, message: "failed to sync secret cache: timed out waiting for the condition"}}}]`)), web, Normal{}, false)
	if len(r.Failures) > 0 {
		t.Errorf("failures = %+v", r.Failures)
	}
}

func TestFailingInitContainer(t *testing.T) {
	r := Read(state(t, webOwner, `
pods:
- metadata: {name: web-1-x, namespace: shop, uid: p1, ownerReferences: [{kind: ReplicaSet, name: web-1, uid: r1, controller: true}]}
  spec: {initContainers: [{name: wait}, {name: setup}], containers: [{name: web}]}
  status:
    phase: Pending
    initContainerStatuses:
    - {name: wait, ready: true, restartCount: 0, state: {terminated: {exitCode: 0, reason: Completed}}}
    - {name: setup, ready: false, restartCount: 0, state: {terminated: {exitCode: 1, reason: Error}}}
    containerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: PodInitializing}}}]`), web, Normal{}, false)
	if f := one(t, r); f.Class != Crash || f.Container != "setup" {
		t.Errorf("failure = %+v", f)
	}
}

func TestPodsThatCannotBeCreated(t *testing.T) {
	message := `pods "web-1-x" is forbidden: violates PodSecurity "restricted:latest": allowPrivilegeEscalation != false`
	r := Read(state(t, `
deployments:
- metadata: {name: web, namespace: shop, uid: d1, generation: 1}
  spec: {replicas: 1}
  status:
    observedGeneration: 1
    conditions: [{type: ReplicaFailure, status: "True", reason: FailedCreate, message: '`+message+`'}]`), web, Normal{}, false)
	if f := one(t, r); f.Class != Blocked || f.Message != message {
		t.Errorf("failure = %+v", f)
	}

	db := []manifest.Key{{Group: "apps", Kind: "StatefulSet", Namespace: "shop", Name: "db"}}
	r = Read(state(t, `
statefulSets:
- metadata: {name: db, namespace: shop, uid: s1, generation: 1}
  spec: {replicas: 1}
  status: {observedGeneration: 1}
events:
- {type: Warning, reason: FailedCreate, message: 'create Pod db-0 in StatefulSet db failed error: exceeded quota', involvedObject: {kind: StatefulSet, name: db, uid: s1}}`), db, Normal{}, false)
	if f := one(t, r); f.Class != Blocked || f.Workload != "StatefulSet/db" || !strings.Contains(f.Message, "exceeded quota") {
		t.Errorf("failure = %+v", f)
	}
}

const killedByLiveness = `
events:
- {type: Warning, reason: Unhealthy, message: 'Readiness probe failed: other', involvedObject: {kind: Pod, name: web-1-x, uid: p1, fieldPath: 'spec.containers{web}'}}
- {type: Warning, reason: Unhealthy, message: 'Liveness probe failed: HTTP probe failed with statuscode: 404', involvedObject: {kind: Pod, name: web-1-x, uid: p1, fieldPath: 'spec.containers{web}'}}
- {type: Normal, reason: Killing, message: 'Container web failed liveness probe, will be restarted', involvedObject: {kind: Pod, name: web-1-x, uid: p1, fieldPath: 'spec.containers{web}'}}`

// A container killed by its probe looks like a crash with exit code 137 or 143.
func TestRestartByLivenessProbeIsNotACrash(t *testing.T) {
	r := Read(state(t, webOwner, killedByLiveness, webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 1, state: {running: {}}, lastState: {terminated: {exitCode: 137, reason: Error}}}]`)), web, Normal{}, false)
	f := one(t, r)
	if f.Class != Liveness || f.Message != "Liveness probe failed: HTTP probe failed with statuscode: 404" {
		t.Errorf("failure = %+v", f)
	}
}

// A crash can be bad luck, and the next try works. A probe that had the container killed will do
// so again, even if it looks fine at the moment.
func TestOnlySomeFailuresAreForgivenWhenTheContainerRunsAgain(t *testing.T) {
	again := webPod(`
phase: Running
containerStatuses: [{name: web, ready: true, restartCount: 1, state: {running: {}}, lastState: {terminated: {exitCode: 1, reason: Error}}}]`)
	forgiving := Normal{Recovers: []Class{Crash}}
	if r := Read(state(t, webOwner, again), web, forgiving, false); len(r.Failures) > 0 || r.Restarts["Deployment/web/web"] != 1 {
		t.Errorf("crashed once and runs again: %+v", r)
	}
	if f := one(t, Read(state(t, webOwner, again), web, Normal{}, false)); f.Class != Crash {
		t.Errorf("failure = %+v", f)
	}
	if f := one(t, Read(state(t, webOwner, killedByLiveness, again), web, forgiving, false)); f.Class != Liveness {
		t.Errorf("failure = %+v", f)
	}
}

func TestNotReadyIsAFailureOnlyWhenItIsLate(t *testing.T) {
	s := state(t, webOwner, webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, started: true, restartCount: 0, state: {running: {}}}]`), `
events:
- {type: Warning, reason: Unhealthy, message: 'Readiness probe failed: dial tcp 10.244.0.7:81: connect: connection refused', involvedObject: {kind: Pod, name: web-1-x, uid: p1, fieldPath: 'spec.containers{web}'}}`)
	if r := Read(s, web, Normal{}, false); len(r.Failures) > 0 {
		t.Errorf("too early: %+v", r.Failures)
	}
	f := one(t, Read(s, web, Normal{}, true))
	if f.Class != Readiness || !strings.Contains(f.Message, "connection refused") {
		t.Errorf("failure = %+v", f)
	}
}

func TestLateWithoutAnyHintIsStuck(t *testing.T) {
	if f := one(t, Read(state(t, webOwner), web, Normal{}, true)); f.Class != Stuck || f.Workload != "Deployment/web" {
		t.Errorf("failure = %+v", f)
	}
}

func TestMissingVolume(t *testing.T) {
	r := Read(state(t, webOwner, webPod(`
phase: Pending
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: ContainerCreating}}}]`), `
events:
- {type: Warning, reason: FailedMount, message: 'MountVolume.SetUp failed for volume "cfg" : configmap "app" not found', involvedObject: {kind: Pod, name: web-1-x, uid: p1}}`), web, Normal{}, false)
	if f := one(t, r); f.Class != Volume || !strings.Contains(f.Message, `configmap "app" not found`) {
		t.Errorf("failure = %+v", f)
	}
}

// A cluster may still report something about the last experiment when the next one has begun,
// and the pods of a StatefulSet have the same names in both.
func TestEventsOfAnEarlierPodDoNotCount(t *testing.T) {
	earlier := func(events string) string { return strings.ReplaceAll(events, "uid: p1", "uid: p0") }
	starting := webPod(`
phase: Pending
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {waiting: {reason: ContainerCreating}}}]`)
	r := Read(state(t, webOwner, starting, earlier(`
events:
- {type: Warning, reason: FailedMount, message: 'configmap "app" not found', involvedObject: {kind: Pod, name: web-1-x, uid: p1}}`)), web, Normal{}, false)
	if len(r.Failures) > 0 {
		t.Errorf("failures = %+v", r.Failures)
	}
	crashed := webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 1, state: {running: {}}, lastState: {terminated: {exitCode: 137, reason: Error}}}]`)
	if f := one(t, Read(state(t, webOwner, earlier(killedByLiveness), crashed), web, Normal{}, false)); f.Class != Crash {
		t.Errorf("failure = %+v", f)
	}
}

func TestOtherWorkloads(t *testing.T) {
	expected := []manifest.Key{
		{Group: "apps", Kind: "StatefulSet", Namespace: "shop", Name: "db"},
		{Group: "apps", Kind: "DaemonSet", Namespace: "shop", Name: "agent"},
		{Kind: "Pod", Namespace: "shop", Name: "solo"},
		{Kind: "Service", Namespace: "shop", Name: "web"},
	}
	ready := `
statefulSets:
- {metadata: {name: db, namespace: shop, generation: 1}, spec: {replicas: 1}, status: {observedGeneration: 1, replicas: 1, readyReplicas: 1, updatedReplicas: 1}}
daemonSets:
- {metadata: {name: agent, namespace: shop, generation: 1}, status: {observedGeneration: 1, desiredNumberScheduled: 1, numberReady: 1, updatedNumberScheduled: 1}}
pods:
- {metadata: {name: solo, namespace: shop}, spec: {containers: [{name: a}]}, status: {phase: Running, conditions: [{type: Ready, status: "True"}]}}`
	if r := Read(state(t, ready), expected, Normal{}, false); !r.Healthy {
		t.Errorf("reading = %+v", r)
	}
	for _, broken := range []string{"readyReplicas: 1", "numberReady: 1", `status: "True"`} {
		value := "status: Unknown"
		if name, _, found := strings.Cut(broken, ": 1"); found {
			value = name + ": 0"
		}
		if r := Read(state(t, strings.Replace(ready, broken, value, 1)), expected, Normal{}, false); r.Healthy {
			t.Errorf("healthy although %s", value)
		}
	}
}

// The first thing that went wrong is the one to look for. A web server that crashes because
// its database has no password is a consequence.
func TestMostTellingFailureComesFirst(t *testing.T) {
	expected := append(slices.Clone(web), manifest.Key{Group: "apps", Kind: "StatefulSet", Namespace: "shop", Name: "db"})
	r := Read(state(t, webOwner, webPod(`
phase: Running
containerStatuses: [{name: web, ready: false, restartCount: 0, state: {terminated: {exitCode: 1, reason: Error}}}]`), `
statefulSets: [{metadata: {name: db, namespace: shop, uid: s1, generation: 1}, spec: {replicas: 1}, status: {observedGeneration: 1}}]
pods:
- metadata: {name: db-0, namespace: shop, uid: p2, ownerReferences: [{kind: StatefulSet, name: db, uid: s1, controller: true}]}
  spec: {containers: [{name: db}]}
  status: {phase: Pending, containerStatuses: [{name: db, ready: false, restartCount: 0, state: {waiting: {reason: CreateContainerConfigError, message: 'secret "db" not found'}}}]}`), expected, Normal{}, false)
	if len(r.Failures) != 2 || r.Failures[0].Class != Config || r.Failures[1].Class != Crash {
		t.Errorf("failures = %+v", r.Failures)
	}
}

func TestServicesWithoutPods(t *testing.T) {
	s := state(t, `
services:
- {metadata: {name: web, namespace: shop}, spec: {selector: {app: web}, ports: [{port: 80}]}}
- {metadata: {name: lost, namespace: shop}, spec: {selector: {app: wbe}, ports: [{port: 80}]}}
- {metadata: {name: outside, namespace: shop}, spec: {type: ExternalName, externalName: example.com}}
- {metadata: {name: manual, namespace: shop}, spec: {ports: [{port: 80}]}}
slices:
- metadata: {name: web-a, namespace: shop, labels: {kubernetes.io/service-name: web}}
  addressType: IPv4
  endpoints: [{addresses: [10.244.0.9], conditions: {ready: true}}]
- metadata: {name: lost-a, namespace: shop, labels: {kubernetes.io/service-name: lost}}
  addressType: IPv4
  endpoints: []`)
	failures := WithoutPods(s)
	if len(failures) != 1 || failures[0].Class != Unreachable || failures[0].Workload != "Service/lost" {
		t.Errorf("failures = %+v", failures)
	}
}

func TestSameFailure(t *testing.T) {
	crash := func(lines ...string) Failure {
		return Failure{Class: Crash, Workload: "Deployment/web", Container: "web", ExitCode: 1, Log: lines}
	}
	config := func(message string) Failure {
		return Failure{Class: Config, Workload: "Deployment/web", Container: "web", Message: message}
	}
	const refused = "waiting for redis: [Errno 111] Connection refused"
	readOnly := crash(
		"2026-12-22T20:15:01Z starting web 1.4.2 pid=1",
		"Traceback (most recent call last):",
		`  File "/app/main.py", line 12, in <module>`,
		"OSError: [Errno 30] Read-only file system: '/tmp/cache.db'")

	for _, test := range []struct {
		name string
		a, b Failure
		same bool
	}{
		{"another time, another pid", readOnly, crash(
			"2026-12-23T08:44:59Z starting web 1.4.2 pid=7",
			"Traceback (most recent call last):",
			`  File "/app/main.py", line 12, in <module>`,
			"OSError: [Errno 30] Read-only file system: '/tmp/cache.db'"), true},
		{"another reason", readOnly, crash(
			"2026-12-23T08:44:59Z starting web 1.4.2 pid=7",
			"Traceback (most recent call last):",
			`  File "/app/main.py", line 5, in <module>`,
			"KeyError: 'DATABASE_URL'"), false},
		{"another container", readOnly, func() Failure { f := readOnly; f.Container = "proxy"; return f }(), false},
		{"another exit code", readOnly, func() Failure { f := readOnly; f.ExitCode = 2; return f }(), false},
		{"another kind of error with the same traceback header",
			crash("Traceback (most recent call last):", "ValueError: invalid port"),
			crash("Traceback (most recent call last):", "KeyError: 'DATABASE_URL'"), false},
		{"the same error after a warning only one of them has",
			crash("WARNING: failed to load plugin metrics", "Error: listen EACCES: permission denied 0.0.0.0:80"),
			crash("Error: listen EACCES: permission denied 0.0.0.0:80"), true},
		{"one of them had to wait longer for its database",
			crash(refused, refused, refused, refused, refused, "OSError: [Errno 30] Read-only file system: '/tmp/cache.db'"), readOnly, true},
		{"one of them had more trouble while waiting",
			crash("waiting for redis: [Errno -3] Temporary failure in name resolution", refused, refused, "waiting for redis: timed out",
				"OSError: [Errno 30] Read-only file system: '/tmp/cache.db'"), readOnly, true},
		{"one of them gave up waiting",
			crash(refused, refused, refused, "cannot reach redis"), crash(refused, "OSError: [Errno 30] Read-only file system: '/tmp/cache.db'"), false},
		{"no line looks like an error, the last ones differ",
			crash("starting", "usage: web [flags]"), crash("starting", "bye"), false},
		{"both silent", crash(), crash(), true},
		{"one silent", readOnly, crash(), false},
		{"another class", readOnly, func() Failure { f := readOnly; f.Class = OutOfMemory; return f }(), false},
		{"another missing secret", config(`secret "db-credentials" not found`), config(`secret "tls" not found`), false},
		{"the same missing key", config(`couldn't find key password in Secret shop/db`), config(`couldn't find key password in Secret shop/db`), true},
		{"another missing key", config(`couldn't find key password in Secret shop/db`), config(`couldn't find key user in Secret shop/db`), false},
		{"the pod name does not matter",
			config(`container has runAsNonRoot and image will run as root (pod: "web-6d5f7c9b8-x2k4p_shop(0c1d2e3f-aaaa-bbbb-cccc-123456789012)", container: web)`),
			config(`container has runAsNonRoot and image will run as root (pod: "web-76f9d8c6b-9tq7z_shop(9f8e7d6c-1111-2222-3333-abcdefabcdef)", container: web)`), true},
	} {
		if got := Same(test.a, test.b); got != test.same {
			t.Errorf("%s: Same = %v, want %v", test.name, got, test.same)
		}
	}
}

func TestRepeatedErrorsAreListedOnce(t *testing.T) {
	log := []string{"error: attempt 1 refused", "error: no route", "error: attempt 2 refused", "error: attempt 3 refused", "fatal: giving up"}
	if got := Errors(log); !slices.Equal(got, []string{"error: no route", "error: attempt 3 refused", "fatal: giving up"}) {
		t.Errorf("errors = %q", got)
	}
}

func TestTitlesReadLikeASentence(t *testing.T) {
	for want, f := range map[string]Failure{
		"Deployment/web keeps crashing (exit code 1)":                {Class: Crash, Workload: "Deployment/web", ExitCode: 1},
		"Deployment/web stops by itself (exit code 0)":               {Class: Crash, Workload: "Deployment/web"},
		"Deployment/web runs out of memory":                          {Class: OutOfMemory, Workload: "Deployment/web"},
		"Service/web cannot be reached":                              {Class: Unreachable, Workload: "Service/web"},
		"Deployment/web is refused by the API server":                {Class: Rejected, Workload: "Deployment/web"},
		"Deployment/web is restarted by its own liveness probe":      {Class: Liveness, Workload: "Deployment/web"},
		"Deployment/web cannot start, something it needs is missing": {Class: Config, Workload: "Deployment/web"},
	} {
		if got := f.Title(); got != want {
			t.Errorf("title = %q, want %q", got, want)
		}
	}
}
