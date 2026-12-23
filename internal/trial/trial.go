// Package trial runs one experiment: it puts a config into an empty sandbox and watches until
// it is clear whether the app works.
//
// How long to watch is learned, not configured. The first run of the good config shows how
// long the app needs to come up, the first run of the bad one how long it needs to break.
package trial

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

// Cluster is what an experiment needs from the sandbox.
type Cluster interface {
	Reset(ctx context.Context) error
	Apply(ctx context.Context, set *manifest.Set) (verdict.Applied, error)
	State(ctx context.Context) (verdict.State, error)
	Log(ctx context.Context, from verdict.Source) (string, error)
	Refuses(ctx context.Context, namespace, service string, port int32) (bool, error)
}

// Runner runs experiments, one at a time.
type Runner struct {
	Cluster Cluster
	// Check is a shell command that must succeed once the app is up. It may be empty.
	Check string
	// Env is added to the environment of Check.
	Env []string

	settle time.Duration // shorter in tests
}

// Plan says what is already known when an experiment starts. The zero Plan with a Timeout is
// for the first run of the good config, about which nothing is known.
type Plan struct {
	// Normal is what the good config does too.
	Normal verdict.Normal
	// ReadyAfter is how long the good config needed to come up.
	ReadyAfter time.Duration
	// Target is the failure being looked for. The experiment ends as soon as it shows up.
	Target *verdict.Failure
	// TargetAfter is how long the bad config needed to fail like that.
	TargetAfter time.Duration
	// MustLast is how long an app has to run before it counts as working.
	MustLast time.Duration
	// Timeout is the longest an app may take to come up, without the time to pull images.
	Timeout time.Duration
	// Exits is how often a program has to end before that counts as a failure. An app that
	// starts before its database often works at the second try. The default is once, except
	// in the first run of the good config, which is there to learn such things.
	Exits int32
}

// Result is the outcome of an experiment. Times do not include pulling images.
type Result struct {
	Healthy bool
	// Failures are sorted, the most telling one first. With a Target it is the target.
	Failures []verdict.Failure
	// Rejected holds the objects the API server refused.
	Rejected []manifest.Key
	Skipped  []manifest.Key
	Warnings []string
	// ReadyAfter is when the app came up, the last time if it did so more than once. WasUp
	// tells whether it ever was.
	ReadyAfter time.Duration
	WasUp      bool
	// FailedAfter is when the first failure showed up.
	FailedAfter time.Duration
	// Lasted is how long the app was watched.
	Lasted time.Duration

	restarts map[string]int32
	dead     map[string]bool
}

// Normal turns what the good config did into what is no failure from now on.
func (r Result) Normal() verdict.Normal {
	return verdict.Normal{Restarts: r.restarts, Services: r.dead}
}

const (
	interval = 400 * time.Millisecond
	// longestPull ends the wait for a registry that sends nothing.
	longestPull = 15 * time.Minute
)

// patience is how long a failure has to last before it counts, for those that sometimes go
// away by themselves.
var patience = map[verdict.Class]time.Duration{
	verdict.Image:         4 * time.Second,
	verdict.Volume:        3 * time.Second,
	verdict.Unschedulable: 3 * time.Second,
	verdict.Config:        time.Second,
	verdict.Blocked:       time.Second,
}

// secondTry is how long a program that ended gets to be started again. Kubernetes waits for up
// to 10 seconds before the first restart, and up to 20 before the second.
const secondTry = 45 * time.Second

// Run does one experiment. An error means that the experiment itself went wrong and says
// nothing about the config.
func (r *Runner) Run(ctx context.Context, set *manifest.Set, plan Plan) (Result, error) {
	if err := r.Cluster.Reset(ctx); err != nil {
		return Result{}, err
	}
	applied, err := r.Cluster.Apply(ctx, set)
	if err != nil {
		return Result{}, err
	}
	w := watch{Runner: r, plan: plan, firstSeen: map[string]time.Duration{}}
	w.Skipped, w.Warnings = applied.Skipped, applied.Warnings
	for _, refused := range applied.Rejections {
		w.Rejected = append(w.Rejected, refused.Object)
		if !plan.Normal.Rejected[refused.Object] {
			w.Failures = append(w.Failures, verdict.Failure{
				Class: verdict.Rejected, Workload: refused.Object.String(), Message: refused.Message,
			})
		}
	}
	if len(w.Failures) > 0 {
		return w.Result, nil
	}
	for _, o := range set.Objects {
		w.expected = append(w.expected, o.Key)
	}
	err = w.watch(ctx, headStart(set))
	return w.Result, err
}

type watch struct {
	*Runner
	Result

	plan      Plan
	expected  []manifest.Key
	clock     time.Duration // time since the start, without pulling images
	firstSeen map[string]time.Duration
	passed    bool            // the user's check was happy once
	recovers  []verdict.Class // failures after which a program gets another try
	lasted    time.Duration   // how long it ran before that
}

func (w *watch) watch(ctx context.Context, headStart time.Duration) error {
	learning := w.plan.ReadyAfter == 0
	normal := w.plan.Normal
	switch {
	case learning: // the good config is expected to work in the end, whatever happens first
		w.plan.Exits = 3
		normal.Recovers = []verdict.Class{verdict.Crash, verdict.OutOfMemory, verdict.Start, verdict.Startup, verdict.Liveness}
	case w.plan.Exits > 1:
		normal.Recovers = []verdict.Class{verdict.Crash}
	}
	w.recovers = normal.Recovers
	readyBy := w.plan.Timeout
	if headStart > readyBy { // it cannot be ready any earlier
		readyBy = headStart + 30*time.Second
	}
	if !learning {
		readyBy = min(readyBy, 2*w.plan.ReadyAfter+8*time.Second+headStart)
	}
	settle := cmp.Or(w.settle, 2*time.Second)
	up, look := false, time.Duration(0)
	broken := time.Duration(-1) // since when something is wrong that the pods do not show
	began, last := time.Now(), time.Now()

	for ; ; w.pause(ctx) {
		if err := ctx.Err(); err != nil {
			return err
		}
		asked := time.Now()
		state, err := w.Cluster.State(ctx)
		if err != nil {
			return err
		}
		now := time.Now()
		if !pulling(state) {
			// A machine that is out of memory gets slow, and this request with it. Then the clock
			// has to be slow as well, or good apps would seem to take too long.
			w.clock += now.Sub(last) - max(0, now.Sub(asked)-interval)
		} else if now.Sub(began) > longestPull {
			w.Failures = []verdict.Failure{{Class: verdict.Image, Message: "pulling the images takes longer than " + longestPull.String()}}
			return nil
		}
		last = now
		w.Lasted = w.clock

		reading := verdict.Read(state, w.expected, normal, w.clock >= readyBy)
		w.restarts = reading.Restarts
		if len(reading.Failures) > 0 {
			done, err := w.judge(ctx, reading.Failures, learning)
			if done || err != nil {
				return err
			}
		}
		if !reading.Healthy {
			up = false
			continue
		}
		if !up {
			up, look, broken = true, w.clock+settle, -1
			w.WasUp, w.ReadyAfter = true, w.clock
			if w.lasted > 0 { // this is another try, which must do better than the last one
				look = w.clock + max(settle, w.lasted*13/10+time.Second)
			}
		}
		if w.clock < look {
			continue
		}
		look = w.clock + time.Second

		trouble, err := w.outside(ctx, state)
		if err != nil {
			return err
		}
		if len(trouble) == 0 {
			broken = -1
			if w.clock >= w.plan.MustLast {
				w.Healthy = true
				return nil
			}
			continue
		}
		if broken < 0 {
			broken = w.clock
		}
		ownCheck := trouble[0].Class == verdict.Check
		switch {
		case ownCheck && w.clock < readyBy, !ownCheck && w.clock-broken < 4*time.Second:
			// It may still go away. Endpoints come a moment after the pods, and apps warm up.
		case learning && !ownCheck:
			w.ignore(trouble)
		default:
			w.Failures, w.FailedAfter = trouble[:1], broken
			if ownCheck {
				return w.addErrors(ctx, state)
			}
			return nil
		}
	}
}

// addErrors puts what the app wrote about its problems in front of what the check said.
func (w *watch) addErrors(ctx context.Context, state verdict.State) error {
	var errors []string
	for _, pod := range state.Pods {
		for _, container := range pod.Status.ContainerStatuses {
			text, err := w.Cluster.Log(ctx, verdict.Source{Namespace: pod.Namespace, Pod: pod.Name, Container: container.Name})
			if err != nil {
				return err
			}
			errors = append(errors, verdict.Errors(strings.Split(text, "\n"))...)
		}
	}
	w.Failures[0].Log = append(errors, w.Failures[0].Log...)
	return nil
}

// ignore learns that nothing in the good config answers for these services. They are not part
// of what can be tested.
func (w *watch) ignore(services []verdict.Failure) {
	if w.plan.Normal.Services == nil {
		w.plan.Normal.Services = map[string]bool{}
	}
	for _, f := range services {
		w.plan.Normal.Services[f.Workload] = true
	}
	w.dead = w.plan.Normal.Services
}

func (w *watch) pause(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(interval):
	}
}

// judge decides whether the failures end the experiment.
func (w *watch) judge(ctx context.Context, failures []verdict.Failure, learning bool) (done bool, err error) {
	seen := map[string]time.Duration{}
	firm := false
	for i := range failures {
		f := &failures[i]
		if err := w.attachLog(ctx, f); err != nil {
			return false, err
		}
		id := string(f.Class) + " " + f.Workload + " " + f.Container
		since, known := w.firstSeen[id]
		if !known {
			since = w.clock
		}
		seen[id] = since

		enough := patience[f.Class]
		if slices.Contains(w.recovers, f.Class) && w.restarts[f.Workload+"/"+f.Container] < w.plan.Exits {
			enough, w.lasted = secondTry, max(w.lasted, since)
		}
		switch {
		case learning && f.Class == verdict.Image:
			enough = 25 * time.Second // time for a second try, registries have bad moments
		case f.Class == verdict.Stuck:
			enough = w.plan.Timeout - since // nothing says what is wrong, it may only be slow
		}
		if w.plan.Target == nil {
			enough += 750 * time.Millisecond // let the failures that belong together come in
		}
		firm = firm || w.clock-since >= enough
	}
	w.firstSeen = seen

	if w.plan.Target != nil {
		for i, f := range failures {
			if verdict.Same(f, *w.plan.Target) && (f.Class != verdict.Stuck || firm) {
				w.Failures = slices.Concat(failures[i:i+1], failures[:i], failures[i+1:])
				w.FailedAfter = w.clock
				return true, nil
			}
		}
		// Something else is wrong. The target may still come, but not for much longer than it
		// took the first time.
		if w.clock < w.plan.TargetAfter*3/2+2*time.Second {
			return false, nil
		}
	}
	if !firm {
		return false, nil
	}
	first := failures[0]
	w.Failures = failures
	w.FailedAfter = seen[string(first.Class)+" "+first.Workload+" "+first.Container]
	return true, nil
}

// attachLog reads what the container had to say. The API server may look at the next run of
// the container already, so an empty log is tried again as the previous one.
func (w *watch) attachLog(ctx context.Context, f *verdict.Failure) error {
	if f.Source.Pod == "" || f.Class == verdict.Config || f.Class == verdict.Image || f.Class == verdict.Start {
		return nil
	}
	text, err := w.Cluster.Log(ctx, f.Source)
	if err == nil && strings.TrimSpace(text) == "" && !f.Source.Previous {
		previous := f.Source
		previous.Previous = true
		text, err = w.Cluster.Log(ctx, previous)
	}
	if err != nil {
		return err
	}
	if text = strings.TrimRight(text, "\n"); text != "" {
		f.Log = strings.Split(text, "\n")
	}
	return nil
}

// outside looks at what the pods do not show: whether services lead to them, and whether the
// user's own check is happy.
func (w *watch) outside(ctx context.Context, state verdict.State) ([]verdict.Failure, error) {
	failures := verdict.WithoutPods(state)
	for _, service := range state.Services {
		name := "Service/" + service.Name
		if len(service.Spec.Selector) == 0 || w.plan.Normal.Services[name] ||
			slices.ContainsFunc(failures, func(f verdict.Failure) bool { return f.Workload == name }) {
			continue
		}
		for _, port := range service.Spec.Ports {
			if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
				continue
			}
			refused, err := w.Cluster.Refuses(ctx, service.Namespace, service.Name, port.Port)
			if err != nil {
				return nil, err
			}
			if refused {
				failures = append(failures, verdict.Failure{
					Class: verdict.Unreachable, Workload: name,
					Message: fmt.Sprintf("port %d goes to port %s of the pod, and nothing listens there", port.Port, port.TargetPort.String()),
				})
				break
			}
		}
	}
	failures = slices.DeleteFunc(failures, func(f verdict.Failure) bool { return w.plan.Normal.Services[f.Workload] })
	// The check runs until it passes, and once more at the end.
	if len(failures) == 0 && w.Check != "" && (!w.passed || w.clock >= w.plan.MustLast) {
		if failure := w.runCheck(ctx); failure != nil {
			return []verdict.Failure{*failure}, ctx.Err()
		}
		w.passed = true
	}
	return failures, ctx.Err()
}

func (w *watch) runCheck(ctx context.Context) *verdict.Failure {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "sh", "-c", w.Check)
	command.Env = append(os.Environ(), w.Env...)
	command.WaitDelay = time.Second
	output, err := command.CombinedOutput()
	if err == nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	return &verdict.Failure{
		Class:   verdict.Check,
		Message: cmp.Or(lines[len(lines)-1], err.Error()),
		Log:     lines[max(0, len(lines)-20):],
	}
}

// pulling tells whether some pod waits for an image to arrive.
func pulling(state verdict.State) bool {
	open := map[string]int32{}
	for _, e := range state.Events {
		count := max(e.Count, 1)
		switch {
		case e.Reason == "Pulling":
			open[string(e.InvolvedObject.UID)] += count
		case e.Reason == "Pulled" && strings.HasPrefix(e.Message, "Successfully pulled"),
			e.Reason == "Failed" && strings.HasPrefix(e.Message, "Failed to pull"):
			open[string(e.InvolvedObject.UID)] -= count
		}
	}
	for _, pod := range state.Pods {
		if open[string(pod.UID)] > 0 {
			return true
		}
	}
	return false
}
