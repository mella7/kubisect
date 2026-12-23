// Package verdict decides whether an app works, what is wrong when it does not, and whether
// two failures are the same one.
//
// It only looks at what the API server reports and never talks to a cluster itself.
package verdict

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/mella7/kubisect/internal/manifest"
)

// Class is the kind of a failure.
type Class string

// The classes, most telling first. When several things are wrong at once, the one that comes
// first here is more likely to be the reason for the others.
const (
	Rejected      Class = "rejected"      // the API server refused the object
	Blocked       Class = "blocked"       // pods could not be created
	Config        Class = "config"        // a Secret, a ConfigMap or a key in one is missing
	Volume        Class = "volume"        // a volume could not be mounted
	Image         Class = "image"         // the image could not be pulled
	Start         Class = "start"         // the container could not be started
	OutOfMemory   Class = "oom"           // the container used more memory than allowed
	Crash         Class = "crash"         // the program ended
	Startup       Class = "startup"       // restarted by the startup probe
	Liveness      Class = "liveness"      // restarted by the liveness probe
	Unschedulable Class = "unschedulable" // no node fits
	Readiness     Class = "readiness"     // running, but never ready
	Unreachable   Class = "unreachable"   // a Service leads nowhere
	Check         Class = "check"         // the user's own check failed
	Stuck         Class = "stuck"         // not up in time, for no visible reason
)

var classes = []Class{
	Rejected, Blocked, Config, Volume, Image, Start, OutOfMemory, Crash, Startup, Liveness,
	Unschedulable, Readiness, Unreachable, Check, Stuck,
}

// Failure is one thing that is wrong with an app.
type Failure struct {
	Class     Class  `json:"class"`
	Workload  string `json:"workload,omitempty"`
	Container string `json:"container,omitempty"`
	ExitCode  int32  `json:"exitCode,omitempty"`
	// Message is the reason in Kubernetes' own words.
	Message string `json:"message,omitempty"`
	// Log holds the last lines the container wrote.
	Log []string `json:"log,omitempty"`
	// Source says where the log can be found.
	Source Source `json:"-"`
}

// Source points to the log of a container.
type Source struct {
	Namespace, Pod, Container string
	// Previous is set when the container runs again, and the log of its last run is needed.
	Previous bool
}

// Title says what is wrong in a few words.
func (f Failure) Title() string {
	what := map[Class]string{
		Rejected:      "is refused by the API server",
		Blocked:       "cannot create its pods",
		Config:        "cannot start, something it needs is missing",
		Volume:        "cannot start, a volume cannot be mounted",
		Image:         "cannot pull its image",
		Start:         "cannot start",
		OutOfMemory:   "runs out of memory",
		Crash:         fmt.Sprintf("keeps crashing (exit code %d)", f.ExitCode),
		Startup:       "is restarted by its own startup probe",
		Liveness:      "is restarted by its own liveness probe",
		Unschedulable: "does not fit on the node",
		Readiness:     "never becomes ready",
		Unreachable:   "cannot be reached",
		Check:         "the check command fails",
		Stuck:         "does not come up",
	}[f.Class]
	if f.Class == Crash && f.ExitCode == 0 {
		what = "stops by itself (exit code 0)"
	}
	return strings.TrimSpace(f.Workload + " " + what)
}

// Normal is what the good config does too, and what is therefore no failure.
type Normal struct {
	// Restarts per container, by "Deployment/web/container".
	Restarts map[string]int32
	// Services that lead nowhere even in the good config, by "Service/web".
	Services map[string]bool
	// Rejected objects that the API server refuses even in the good config.
	Rejected map[manifest.Key]bool
	// Recovers lists what a container may have ended with and still be fine, as long as it
	// runs again.
	Recovers []Class
}

// Reading is what a State says about an app.
type Reading struct {
	Healthy  bool
	Failures []Failure
	Restarts map[string]int32
}

// Read judges the expected workloads. late means that a working config would be up by now,
// only then does "not ready" count as a failure.
func Read(state State, expected []manifest.Key, normal Normal, late bool) Reading {
	r := Reading{Healthy: true, Restarts: map[string]int32{}}
	for _, key := range expected {
		w, isWorkload := find(state, key)
		if !isWorkload {
			continue
		}
		pods := state.podsOf(w)
		failures := w.readPods(state, pods, normal, r.Restarts)
		if message := w.blocked(state, pods); message != "" {
			failures = append(failures, Failure{Class: Blocked, Workload: w.name, Message: message})
		}
		up := w.up || late && w.finishes && running(pods)
		if late && !up && len(failures) == 0 {
			failures = append(failures, w.whyLate(state, pods))
		}
		r.Healthy = r.Healthy && up && len(failures) == 0
		r.Failures = append(r.Failures, failures...)
	}
	SortByCause(r.Failures)
	return r
}

// SortByCause puts the failure that most likely explains the others first.
func SortByCause(failures []Failure) {
	slices.SortStableFunc(failures, func(a, b Failure) int {
		return cmp.Compare(slices.Index(classes, a.Class), slices.Index(classes, b.Class))
	})
}

// workload is what matters about a Deployment, a StatefulSet and so on.
type workload struct {
	name     string // "Deployment/web"
	key      manifest.Key
	uid      types.UID
	up       bool
	finishes bool   // a Job, where ending is fine
	refusal  string // the reason why pods cannot be created, when the object says so itself
}

// find looks up a workload. It returns false for kinds that do not run anything.
func find(state State, key manifest.Key) (workload, bool) {
	w := workload{name: key.String(), key: key}
	is := func(m metav1.ObjectMeta) bool { return m.Name == key.Name && m.Namespace == key.Namespace }
	wanted := func(replicas *int32) int32 {
		if replicas == nil {
			return 1
		}
		return *replicas
	}
	switch key.Kind {
	case "Deployment":
		for _, d := range state.Deployments {
			if !is(d.ObjectMeta) {
				continue
			}
			n := wanted(d.Spec.Replicas)
			w.uid = d.UID
			w.up = d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas >= n &&
				d.Status.AvailableReplicas >= n && d.Status.UnavailableReplicas == 0
			for _, c := range d.Status.Conditions {
				if c.Type == "ReplicaFailure" && c.Status == corev1.ConditionTrue {
					w.refusal = c.Message
				}
			}
		}
	case "ReplicaSet":
		for _, r := range state.ReplicaSets {
			if is(r.ObjectMeta) {
				w.uid = r.UID
				w.up = r.Status.ObservedGeneration >= r.Generation && r.Status.ReadyReplicas >= wanted(r.Spec.Replicas)
			}
		}
	case "StatefulSet":
		for _, s := range state.StatefulSets {
			if is(s.ObjectMeta) {
				w.uid = s.UID
				w.up = s.Status.ObservedGeneration >= s.Generation && s.Status.ReadyReplicas >= wanted(s.Spec.Replicas)
			}
		}
	case "DaemonSet":
		for _, d := range state.DaemonSets {
			if is(d.ObjectMeta) {
				w.uid = d.UID
				w.up = d.Status.ObservedGeneration >= d.Generation && d.Status.NumberReady >= d.Status.DesiredNumberScheduled
			}
		}
	case "Job":
		w.finishes = true
		for _, j := range state.Jobs {
			if is(j.ObjectMeta) {
				w.uid = j.UID
				w.up = slices.ContainsFunc(j.Status.Conditions, func(c batchv1.JobCondition) bool {
					return c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue
				})
			}
		}
	case "Pod":
		for _, p := range state.Pods {
			if is(p.ObjectMeta) {
				w.uid = p.UID
				w.up = p.Status.Phase == corev1.PodSucceeded || isReady(p)
			}
		}
	default:
		return w, false
	}
	return w, true
}

func isReady(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func running(pods []corev1.Pod) bool {
	return slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.Status.Phase == corev1.PodRunning })
}

// podsOf returns the pods a workload controls. Between a Deployment and its pods sits a
// ReplicaSet.
func (s State) podsOf(w workload) []corev1.Pod {
	var pods []corev1.Pod
	for _, pod := range s.Pods {
		if pod.Namespace != w.key.Namespace {
			continue
		}
		if w.key.Kind == "Pod" {
			if pod.Name == w.key.Name {
				pods = append(pods, pod)
			}
			continue
		}
		owner := metav1.GetControllerOf(&pod)
		if owner != nil && owner.Kind == "ReplicaSet" && w.key.Kind == "Deployment" {
			for _, r := range s.ReplicaSets {
				if r.UID == owner.UID {
					owner = metav1.GetControllerOf(&r)
					break
				}
			}
		}
		if owner != nil && owner.UID == w.uid && w.uid != "" {
			pods = append(pods, pod)
		}
	}
	return pods
}

// readPods finds what is wrong with the containers. Every failure is reported once, no
// matter how many replicas have it.
func (w workload) readPods(state State, pods []corev1.Pod, normal Normal, restarts map[string]int32) []Failure {
	var failures []Failure
	report := func(f Failure) {
		f.Workload = w.name
		for _, known := range failures {
			if known.Class == f.Class && known.Container == f.Container {
				return
			}
		}
		failures = append(failures, f)
	}
	failedRuns := map[string]int32{} // of a Job, where every try is a new pod
	for _, pod := range pods {
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
				report(Failure{Class: Unschedulable, Message: c.Message})
			}
		}
		starting := false
		statuses := slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
		for i, c := range statuses {
			id := w.name + "/" + c.Name
			source := Source{Namespace: pod.Namespace, Pod: pod.Name, Container: c.Name, Previous: c.State.Running != nil}

			if waiting := c.State.Waiting; waiting != nil {
				if class, message := whyWaiting(waiting); class != "" {
					report(Failure{Class: class, Container: c.Name, Message: message, Source: source})
				}
				starting = starting || waiting.Reason == "ContainerCreating" || waiting.Reason == "PodInitializing"
			}

			exits := c.RestartCount
			ended := c.LastTerminationState.Terminated
			if now := c.State.Terminated; now != nil {
				ended = now
			}
			if ended != nil && c.State.Running == nil {
				exits++
			}
			isInit := i < len(pod.Status.InitContainerStatuses)
			if ended != nil && ended.ExitCode == 0 && (isInit || pod.Spec.RestartPolicy == corev1.RestartPolicyNever || pod.Spec.RestartPolicy == corev1.RestartPolicyOnFailure) {
				ended = nil // it did its work
				exits = 0
			}
			if w.finishes {
				failedRuns[id] += exits
				exits = failedRuns[id]
			}
			restarts[id] = max(restarts[id], exits)
			if ended != nil && exits > normal.Restarts[id] {
				f := state.whyEnded(pod, c.Name, ended)
				f.Container, f.Source = c.Name, source
				if c.State.Running == nil || !slices.Contains(normal.Recovers, f.Class) {
					report(f)
				}
			}
		}
		if starting {
			if message := state.mountProblem(pod); message != "" {
				report(Failure{Class: Volume, Message: message})
			}
		}
		if len(statuses) == 0 && pod.Status.Phase == corev1.PodFailed {
			report(Failure{Class: Stuck, Message: strings.TrimSpace(pod.Status.Reason + " " + pod.Status.Message)})
		}
	}
	return failures
}

func whyWaiting(waiting *corev1.ContainerStateWaiting) (Class, string) {
	message := waiting.Message
	switch waiting.Reason {
	case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull", "ImageInspectError", "RegistryUnavailable":
		if _, reason, found := strings.Cut(message, "ErrImagePull: "); found {
			message = reason
		}
		return Image, message
	case "CreateContainerConfigError":
		switch {
		case isTransient(message):
			return "", ""
		case strings.Contains(message, "not found") || strings.Contains(message, "couldn't find"):
			return Config, message
		}
		return Start, message
	case "CreateContainerError", "RunContainerError", "PostStartHookError":
		return Start, withoutRuntimeNoise(message)
	}
	return "", ""
}

// isTransient recognises what the kubelet says while it has not seen a new object yet.
func isTransient(message string) bool {
	return strings.Contains(message, "failed to sync") || strings.Contains(message, "timed out waiting for the condition") ||
		strings.Contains(message, "not registered")
}

// withoutRuntimeNoise keeps the end of "failed to create containerd task: failed to create
// shim task: ... unable to start container process: exec: ...: unknown".
func withoutRuntimeNoise(message string) string {
	for _, noise := range []string{"unable to start container process: ", "error during container init: ", "failed to create containerd task: "} {
		if _, rest, found := strings.Cut(message, noise); found {
			message = rest
		}
	}
	return strings.TrimSuffix(message, ": unknown")
}

func (s State) whyEnded(pod corev1.Pod, container string, ended *corev1.ContainerStateTerminated) Failure {
	switch ended.Reason {
	case "OOMKilled":
		return Failure{Class: OutOfMemory}
	case "StartError", "ContainerCannotRun":
		return Failure{Class: Start, Message: withoutRuntimeNoise(ended.Message)}
	}
	for class, probe := range map[Class]string{Liveness: "liveness", Startup: "startup"} {
		if s.lastEvent(pod, "Killing", "Container "+container+" failed "+probe+" probe") != "" {
			return Failure{Class: class, Message: s.lastEvent(pod, "Unhealthy", strings.ToUpper(probe[:1])+probe[1:]+" probe failed")}
		}
	}
	return Failure{Class: Crash, ExitCode: ended.ExitCode, Message: ended.Message}
}

// lastEvent returns the latest event of a pod with this reason and beginning.
func (s State) lastEvent(pod corev1.Pod, reason, beginning string) string {
	var latest corev1.Event
	for _, e := range s.Events {
		if e.InvolvedObject.UID != pod.UID || e.Reason != reason || !strings.HasPrefix(e.Message, beginning) {
			continue
		}
		if latest.Message == "" || !e.LastTimestamp.Before(&latest.LastTimestamp) {
			latest = e
		}
	}
	return latest.Message
}

func (s State) mountProblem(pod corev1.Pod) string {
	for _, e := range s.Events {
		if e.InvolvedObject.UID == pod.UID && (e.Reason == "FailedMount" || e.Reason == "FailedAttachVolume") && !isTransient(e.Message) {
			return e.Message
		}
	}
	return ""
}

// blocked returns why the controller cannot create pods.
func (w workload) blocked(state State, pods []corev1.Pod) string {
	if w.refusal != "" || len(pods) > 0 {
		return w.refusal
	}
	message := ""
	for _, e := range state.Events {
		if e.Reason == "FailedCreate" && e.InvolvedObject.UID == w.uid && w.uid != "" {
			message = e.Message
		}
	}
	return message
}

func (w workload) whyLate(state State, pods []corev1.Pod) Failure {
	for _, pod := range pods {
		for _, c := range pod.Status.ContainerStatuses {
			if c.State.Running == nil || c.Ready {
				continue
			}
			f := Failure{Class: Readiness, Workload: w.name, Container: c.Name, Source: Source{Namespace: pod.Namespace, Pod: pod.Name, Container: c.Name}}
			if f.Message = state.lastEvent(pod, "Unhealthy", "Startup probe failed"); f.Message != "" {
				f.Class = Startup
				return f
			}
			f.Message = state.lastEvent(pod, "Unhealthy", "Readiness probe failed")
			return f
		}
	}
	f := Failure{Class: Stuck, Workload: w.name}
	for _, e := range state.Events {
		if e.Type != corev1.EventTypeWarning {
			continue
		}
		if e.InvolvedObject.UID == w.uid || slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.UID == e.InvolvedObject.UID }) {
			f.Message = e.Message
		}
	}
	return f
}

// WithoutPods finds Services that no ready pod stands behind.
func WithoutPods(state State) []Failure {
	var failures []Failure
	for _, service := range state.Services {
		if len(service.Spec.Selector) == 0 || service.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		ready := false
		for _, slice := range state.Slices {
			if slice.Namespace != service.Namespace || slice.Labels["kubernetes.io/service-name"] != service.Name {
				continue
			}
			for _, endpoint := range slice.Endpoints {
				ready = ready || endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready
			}
		}
		if !ready {
			failures = append(failures, Failure{
				Class:    Unreachable,
				Workload: "Service/" + service.Name,
				Message:  "no ready pod matches its selector " + metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: service.Spec.Selector}),
			})
		}
	}
	return failures
}
