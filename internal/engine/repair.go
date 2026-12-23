package engine

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/fix"
	"github.com/mella7/kubisect/internal/lines"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/posture"
)

// repair tries fixes for every cause and puts the best ones into one config.
func (s *Session) repair(ctx context.Context) error {
	fixed := s.badWithout(nil)
	complete := true
	for i := range s.causes {
		cause := &s.causes[i]
		others := slices.Delete(slices.Clone(s.causes), i, i+1)
		c := fix.Case{
			Bad:     s.badWithout(others),
			Cause:   cause.Changes,
			Symptom: cause.Symptom,
			Without: func(id string) *manifest.Set { return s.badWithout(others, id) },
		}
		var err error
		if cause.Fixes, err = s.tryAll(ctx, c, s.badWithout(s.causes)); err != nil {
			return err
		}
		if best := cause.Fixes[0]; best.Works {
			fixed = delta.Merge(c.Bad, fixed, best.Config)
		} else {
			complete = false
		}
	}
	if !complete {
		return nil
	}
	if len(s.causes) > 1 {
		together, err := s.try(ctx, Step{Phase: PhaseFix, Title: "All fixes together"}, fixed, nil)
		if err != nil {
			return err
		}
		if !together.Healthy {
			s.Note("the best fixes do not work together, so the fixed config takes all causes back")
			fixed = s.badWithout(s.causes)
		}
	}
	s.report.Fixed = inOrderOf(s.bad, fixed)
	return nil
}

// tryAll runs every fix for one cause. undone is the config without the cause, which works.
func (s *Session) tryAll(ctx context.Context, c fix.Case, undone *manifest.Set) ([]fix.Tried, error) {
	var all []fix.Tried
	seen := map[string]bool{}
	last := s.report.Runs + maxFixRuns
	for _, candidate := range fix.Propose(c) {
		if id := fingerprint(candidate.Config); !seen[id] {
			seen[id] = true
			tried, err := s.tryFix(ctx, c, candidate, last)
			if err != nil {
				fix.Rank(all)
				return all, err
			}
			all = append(all, tried)
		}
	}
	if len(c.Cause) > 1 && !slices.ContainsFunc(all, func(t fix.Tried) bool { return t.Works }) {
		title := fmt.Sprintf("Take back all %d changes", len(c.Cause))
		tried := fix.Tried{Candidate: fix.Candidate{Title: title, Config: undone, Undo: true}, Works: true}
		all = append(all, compare(c.Bad, tried))
	}
	fix.Rank(all)
	return all, nil
}

// tryFix runs a fix, and better versions of it as long as there are any.
func (s *Session) tryFix(ctx context.Context, c fix.Case, candidate fix.Candidate, last int) (fix.Tried, error) {
	for {
		tried := compare(c.Bad, fix.Tried{Candidate: candidate})
		if !candidate.Undo {
			if tried.Refused = posture.Allowed(c.Bad, candidate.Config); tried.Refused != nil {
				return tried, nil //nolint:nilerr // being refused is an outcome
			}
		}
		result, err := s.try(ctx, Step{Phase: PhaseFix, Title: candidate.Title}, candidate.Config, &c.Symptom)
		if err != nil {
			return tried, err
		}
		if tried.Works = result.Healthy; tried.Works {
			return tried, nil
		}
		tried.Failure = &result.Failures[0]
		if candidate.Improve == nil || s.report.Runs >= last {
			return tried, nil
		}
		better := candidate.Improve(*tried.Failure)
		if better == nil {
			return tried, nil
		}
		candidate = *better
	}
}

// NotTestable says why no fix can be tested.
type NotTestable struct {
	Status Status
	reason string
}

func (e NotTestable) Error() string { return e.reason }

// Try judges a fix that somebody else came up with: a whole config, to be used in place of
// the bad one. The error is NotTestable when the configs are not what they should be.
func (s *Session) Try(ctx context.Context, title string, config *manifest.Set) (fix.Tried, error) {
	if !s.learned {
		status, err := s.learn(ctx)
		switch {
		case err != nil:
			return fix.Tried{}, err
		case status == GoodFails:
			return fix.Tried{}, NotTestable{status, "the good config does not work in the sandbox, so fixes cannot be tested: " + s.symptom.Title()}
		case status == BadWorks:
			return fix.Tried{}, NotTestable{status, "the bad config works in the sandbox, there is nothing to fix"}
		}
	}
	config = config.Clone()
	manifest.Align(config, s.bad.Clone())
	return s.tryFix(ctx, fix.Case{Bad: s.bad, Symptom: *s.symptom}, fix.Candidate{Title: cmp.Or(title, "Your fix"), Config: config}, 0)
}

// compare says how much a fix changes, and what it gives up.
func compare(bad *manifest.Set, tried fix.Tried) fix.Tried {
	tried.Weaker = posture.Weaker(bad, tried.Config)
	for _, o := range bad.Objects {
		after, _ := tried.Config.Get(o.Key)
		tried.Lines += lines.Changed(o.YAML(), after.YAML())
	}
	for _, o := range tried.Config.Objects {
		if _, inBoth := bad.Get(o.Key); !inBoth {
			tried.Lines += lines.Changed("", o.YAML())
		}
	}
	return tried
}

// inOrderOf sorts the objects like in another config. New ones come last.
func inOrderOf(like, config *manifest.Set) *manifest.Set {
	position := func(o manifest.Object) int {
		for i, other := range like.Objects {
			if other.Key == o.Key {
				return i
			}
		}
		return len(like.Objects)
	}
	slices.SortStableFunc(config.Objects, func(a, b manifest.Object) int { return cmp.Compare(position(a), position(b)) })
	return config
}
