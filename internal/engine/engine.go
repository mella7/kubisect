// Package engine finds the changes that break an app, by experiment.
//
// It knows nothing about clusters. It decides which config to run next, and what the outcome
// says about the changes in it.
package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mella7/kubisect/internal/adapt"
	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/fix"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/trial"
	"github.com/mella7/kubisect/internal/verdict"
)

// Runner runs one config from scratch and says how the app did.
type Runner interface {
	Run(ctx context.Context, config *manifest.Set, plan trial.Plan) (trial.Result, error)
}

// Options say how far to go.
type Options struct {
	// Timeout is the longest an app may take to come up, without the time to pull images.
	Timeout time.Duration
	// Watch is how long the bad config has to run before it counts as working.
	Watch time.Duration
	// MaxRuns ends the search after this many experiments. Zero means no limit.
	MaxRuns int
	// AllowEgress is set when pods may use the network outside of the cluster.
	AllowEgress bool
	// Fix makes Find look for a repair, too.
	Fix bool
}

const (
	// DefaultTimeout and DefaultWatch are used when Options do not say otherwise.
	DefaultTimeout = 2 * time.Minute
	DefaultWatch   = 30 * time.Second
	// firstLook is how long the good config is watched at first. Most bad ones break earlier,
	// and then this run has shown enough.
	firstLook = 6 * time.Second
	// maxCauses ends the search in configs where nearly everything is wrong.
	maxCauses = 5
	// maxFixRuns is how many experiments the repair of one cause may take.
	maxFixRuns = 12
)

// Engine runs searches.
type Engine struct {
	Runner Runner
	// Knows tells whether the sandbox has this kind of object.
	Knows   func(manifest.Key) bool
	Options Options
	// OnStep hears about every experiment, before and after it. It may be nil.
	OnStep func(Step)
}

// Status is how a search ended.
type Status string

// The ways a search can end.
const (
	Found      Status = "found"
	BadWorks   Status = "bad-works"  // the bad config works in the sandbox
	GoodFails  Status = "good-fails" // the good config does not work in the sandbox
	Identical  Status = "identical"  // there are no differences
	Untestable Status = "untestable" // none of the differences exists in the sandbox
	Stopped    Status = "stopped"    // interrupted, or out of experiments
)

// Report is the outcome of a search.
type Report struct {
	Status Status
	// Differences counts all of them, Untestable lists those that make no difference in the
	// sandbox and could not be tested.
	Differences int
	Untestable  []delta.Change
	// Symptom is what is wrong with the bad config, or with the good one for GoodFails.
	Symptom *verdict.Failure
	Causes  []Cause
	// Interrupted is set when there was more to do. A Found cause is proven anyway, but not all
	// of its fixes were tested.
	Interrupted bool
	// Suspects is as far as a stopped search got: the cause is among these.
	Suspects []delta.Change
	// Left is what is still wrong without the causes, when the search did not find it all.
	Left *verdict.Failure
	// Notes say how the sandbox differs from a real cluster.
	Notes []string
	Runs  int
	Took  time.Duration
	// Bad is the bad config, and Fixed the same with the best fixes in it.
	Bad, Fixed *manifest.Set
}

// Cause is a smallest group of changes that breaks the app. They do it together: when there
// is more than one, each is needed.
type Cause struct {
	Changes []delta.Change
	Symptom verdict.Failure
	// Narrowed is how the number of suspects went down.
	Narrowed []int
	// Fixes are the repairs that were tried, best first.
	Fixes []fix.Tried
}

// Phase is a part of the search.
type Phase string

// The phases, in the order they start.
const (
	PhaseGood   Phase = "good"
	PhaseBad    Phase = "bad"
	PhaseSearch Phase = "search"
	PhaseProof  Phase = "proof"
	PhaseFix    Phase = "fix"
)

// Outcome is how an experiment went.
type Outcome string

// The outcomes. Differs means that the app fails, but not in the way being looked for.
const (
	Works   Outcome = "works"
	Fails   Outcome = "fails"
	Differs Outcome = "fails differently"
)

// Step is one experiment, reported before and after it.
type Step struct {
	Run   int
	Phase Phase
	// Trying of Suspects changes are in this experiment. When it is only one, Change names it.
	Trying, Suspects int
	Change           string
	// Title is the fix being tried.
	Title string

	Done    bool
	Outcome Outcome
	Failure *verdict.Failure
	Took    time.Duration
}

// Describe says which config runs.
func (s Step) Describe() string {
	switch s.Phase {
	case PhaseGood:
		return "the good config"
	case PhaseBad:
		return "the bad config"
	case PhaseSearch:
		if s.Trying == 1 {
			return "the good config with 1 change: " + s.Change
		}
		return fmt.Sprintf("the good config with %d changes", s.Trying)
	case PhaseProof:
		return "the bad config without what was found"
	}
	return "fix: " + s.Title
}

// Session is the work on one pair of configs. It remembers every experiment.
type Session struct {
	*Engine
	adapter  *adapt.Adapter
	compared *delta.Comparison
	bad      *manifest.Set
	report   *Report

	ignored map[string]bool // changes that make no difference in the sandbox, by ID
	whole   map[string]bool // changes that only fail as a whole, by ID
	causes  []Cause
	known   map[string]outcome // by fingerprint of the config

	normal      verdict.Normal
	readyAfter  time.Duration
	targetAfter time.Duration
	mustLast    time.Duration
	symptom     *verdict.Failure
	learned     bool // both configs did what they should, and symptom is that of the bad one
}

type outcome struct {
	trial.Result
	target *verdict.Failure // what the experiment was looking for
}

var errOutOfRuns = errors.New("out of experiments")

// Find looks for the causes.
func (e *Engine) Find(ctx context.Context, good, bad *manifest.Set) (*Report, error) {
	return e.Start(good, bad).Find(ctx)
}

// Start begins the work on two configs without running anything. Both must be clean.
func (e *Engine) Start(good, bad *manifest.Set) *Session {
	good, bad = good.Clone(), bad.Clone()
	_, notes := manifest.Align(good, bad)
	s := &Session{
		Engine:   e,
		adapter:  adapt.New(good, adapt.Options{Knows: e.Knows, AllowEgress: e.Options.AllowEgress}),
		compared: delta.Compare(good, bad),
		bad:      bad,
		report:   &Report{Bad: bad},
		ignored:  map[string]bool{},
		whole:    map[string]bool{},
		known:    map[string]outcome{},
	}
	s.Note(slices.Concat(good.Notes, bad.Notes, notes)...)
	for _, config := range []*manifest.Set{good, bad} {
		_, notes := s.adapter.Adapt(config)
		s.Note(notes...)
	}
	return s
}

// Note adds to what the report says about how the sandbox differs from a real cluster.
func (s *Session) Note(notes ...string) {
	for _, note := range notes {
		if !slices.Contains(s.report.Notes, note) {
			s.report.Notes = append(s.report.Notes, note)
		}
	}
}

// Bad returns the bad config, in the namespace that both configs were brought to.
func (s *Session) Bad() *manifest.Set { return s.bad }

// Differences returns how the bad config differs from the good one.
func (s *Session) Differences() []delta.Change { return s.compared.Changes() }

// Notes returns what was noted so far.
func (s *Session) Notes() []string { return s.report.Notes }

// Find looks for the causes. When it is interrupted, the report holds what was known by then.
func (s *Session) Find(ctx context.Context) (*Report, error) {
	began := time.Now()
	err := s.find(ctx)
	s.report.Took += time.Since(began)
	if errors.Is(err, errOutOfRuns) || err != nil && ctx.Err() != nil {
		err = nil
		s.report.Interrupted = true
		if s.report.Status != Found {
			s.report.Status = Stopped
		}
	}
	return s.report, err
}

func (s *Session) find(ctx context.Context) error {
	r := s.report
	changes := s.compared.Changes()
	if r.Differences = len(changes); len(changes) == 0 {
		r.Status = Identical
		return nil
	}
	s.setAside(changes)
	if len(r.Untestable) == len(changes) {
		r.Status = Untestable
		return nil
	}
	status, err := s.learn(ctx)
	if status != "" || err != nil {
		r.Status, r.Symptom = status, s.symptom
		return err
	}
	r.Symptom = s.symptom
	err = s.findCauses(ctx, *s.symptom)
	r.Causes = s.causes
	if err != nil {
		return err
	}
	if r.Left != nil {
		r.Status = Stopped
		return nil
	}
	r.Status = Found
	if s.Options.Fix {
		err = s.repair(ctx)
		r.Causes = s.causes
	}
	return err
}

// setAside finds the changes that the sandbox cannot test, because the config that runs in it
// is the same with and without them.
func (s *Session) setAside(changes []delta.Change) {
	prepared := func(ids ...string) string {
		config, _ := s.adapter.Adapt(s.compared.With(ids...))
		return fingerprint(config)
	}
	without := prepared()
	var all, testable []string
	for _, change := range changes {
		all = append(all, change.ID)
		if prepared(change.ID) != without {
			testable = append(testable, change.ID)
		}
	}
	if len(testable) > 0 && prepared(testable...) != prepared(all...) {
		return // some of them matter together
	}
	for _, change := range changes {
		if !slices.Contains(testable, change.ID) {
			s.ignored[change.ID] = true
			s.report.Untestable = append(s.report.Untestable, change)
		}
	}
}

// learn runs both configs as they are, to know what working and failing look like. A status
// means that there is nothing to search for.
func (s *Session) learn(ctx context.Context) (Status, error) {
	good, err := s.runGood(ctx)
	if err != nil {
		return "", err
	}
	if !good.Healthy {
		s.symptom = &good.Failures[0]
		return GoodFails, nil
	}

	s.mustLast = max(cmp.Or(s.Options.Watch, DefaultWatch), min(trial.StrikeTime(s.bad)+3*time.Second, s.timeout()))
	bad, err := s.try(ctx, Step{Phase: PhaseBad}, s.badWithout(nil), nil)
	if err != nil {
		return "", err
	}
	if bad.Healthy {
		return BadWorks, nil
	}
	s.mustLast = 0
	s.symptom = &bad.Failures[0]
	good, err = s.expect(ctx, bad)
	if err != nil {
		return "", err
	}
	if !good.Healthy {
		s.symptom = &good.Failures[0]
		return GoodFails, nil
	}
	s.learned = true
	return "", nil
}

// runGood runs the good config for the first time. Objects that the sandbox refuses in there
// are ignored from then on, unless they are what runs the app.
func (s *Session) runGood(ctx context.Context) (trial.Result, error) {
	s.mustLast = firstLook
	good, err := s.try(ctx, Step{Phase: PhaseGood}, s.compared.With(), nil)
	if err != nil {
		return good, err
	}
	refused := map[manifest.Key]bool{}
	config := s.compared.With()
	for _, key := range good.Rejected {
		if o, _ := config.Get(key); o.PodSpec() != nil {
			return good, nil
		}
		refused[key] = true
	}
	onlyRefusals := !slices.ContainsFunc(good.Failures, func(f verdict.Failure) bool { return f.Class != verdict.Rejected })
	if !good.Healthy && onlyRefusals && len(refused) > 0 {
		s.normal.Rejected = refused
		for _, key := range good.Rejected {
			s.Note("ignored, the sandbox refuses it in the good config too: " + key.String())
		}
		clear(s.known)
		if good, err = s.try(ctx, Step{Phase: PhaseGood}, config, nil); err != nil {
			return good, err
		}
	}
	normal := good.Normal()
	normal.Rejected = s.normal.Rejected
	s.normal, s.readyAfter = normal, max(good.ReadyAfter, time.Millisecond)
	return good, nil
}

// expect prepares for a failure that needs some time to show up. From now on a config only
// works when it lasts longer than that, and so the good one has to prove that it does.
func (s *Session) expect(ctx context.Context, failed trial.Result) (good trial.Result, err error) {
	s.targetAfter = failed.FailedAfter
	if failed.WasUp {
		s.mustLast = max(s.mustLast, failed.FailedAfter*13/10+time.Second)
	}
	return s.try(ctx, Step{Phase: PhaseGood}, s.compared.With(), nil)
}

func (s *Session) timeout() time.Duration { return cmp.Or(s.Options.Timeout, DefaultTimeout) }

// try runs a config, unless the answer is known. target is the failure being looked for, if any.
func (s *Session) try(ctx context.Context, step Step, config *manifest.Set, target *verdict.Failure) (trial.Result, error) {
	adapted, _ := s.adapter.Adapt(config)
	id := fingerprint(adapted)
	if known, ok := s.known[id]; ok && s.answers(known, target) {
		return known.Result, nil
	}
	if err := ctx.Err(); err != nil {
		return trial.Result{}, err
	}
	if s.Options.MaxRuns > 0 && s.report.Runs >= s.Options.MaxRuns {
		return trial.Result{}, errOutOfRuns
	}
	s.report.Runs++
	step.Run = s.report.Runs
	s.tell(step)

	began := time.Now()
	result, err := s.Runner.Run(ctx, adapted, trial.Plan{
		Normal: s.normal, ReadyAfter: s.readyAfter, Target: target, TargetAfter: s.targetAfter,
		MustLast: s.mustLast, Timeout: s.timeout(),
		Exits: 2, // one crash can be bad luck
	})
	if err != nil {
		return trial.Result{}, err
	}
	s.known[id] = outcome{result, target}

	step.Done, step.Took, step.Outcome = true, time.Since(began), Works
	if !result.Healthy {
		step.Outcome, step.Failure = Fails, &result.Failures[0]
		if target != nil && !shows(result, *target) {
			step.Outcome = Differs
		}
	}
	s.tell(step)
	return result, nil
}

// answers tells whether an earlier experiment also answers this question. One that stopped at
// the failure it was looking for may have missed another.
func (s *Session) answers(known outcome, target *verdict.Failure) bool {
	switch {
	case known.Healthy:
		return known.Lasted >= s.mustLast
	case target == nil:
		return true
	}
	return shows(known.Result, *target) || known.target != nil && verdict.Same(*known.target, *target)
}

// forgetOther makes sure that a config runs again when it failed, but not like the target.
func (s *Session) forgetOther(config *manifest.Set, target verdict.Failure) {
	adapted, _ := s.adapter.Adapt(config)
	id := fingerprint(adapted)
	if known, ok := s.known[id]; ok && !known.Healthy && !shows(known.Result, target) {
		delete(s.known, id)
	}
}

func shows(result trial.Result, target verdict.Failure) bool {
	return slices.ContainsFunc(result.Failures, func(f verdict.Failure) bool { return verdict.Same(f, target) })
}

func (s *Session) tell(step Step) {
	if s.OnStep != nil {
		s.OnStep(step)
	}
}

// badWithout returns the bad config with the changes of some causes taken back.
func (s *Session) badWithout(causes []Cause, more ...string) *manifest.Set {
	var ids []string
	for _, change := range s.compared.Changes() {
		if !slices.Contains(more, change.ID) && !partOf(causes, change.ID) {
			ids = append(ids, change.ID)
		}
	}
	return s.compared.With(ids...)
}

func partOf(causes []Cause, id string) bool {
	return slices.ContainsFunc(causes, func(c Cause) bool {
		return slices.ContainsFunc(c.Changes, func(change delta.Change) bool { return change.ID == id })
	})
}

// fingerprint is equal for equal configs, whatever the order of their objects.
func fingerprint(config *manifest.Set) string {
	objects := make([]string, len(config.Objects))
	for i, o := range config.Objects {
		text, _ := json.Marshal(o.Body) // plain trees always encode, with sorted fields
		objects[i] = string(text)
	}
	slices.Sort(objects)
	return strings.Join(objects, "\n")
}
