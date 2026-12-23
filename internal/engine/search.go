package engine

import (
	"context"
	"slices"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/reduce"
	"github.com/mella7/kubisect/internal/suspect"
	"github.com/mella7/kubisect/internal/verdict"
)

// findCauses finds one cause after the other, until the bad config works without them. The
// first failure often hides the next one.
func (s *Session) findCauses(ctx context.Context, symptom verdict.Failure) error {
	for {
		cause, err := s.locate(ctx, symptom)
		if err != nil {
			s.report.Suspects = cause.Changes
			return err
		}
		s.causes = append(s.causes, cause)

		rest, err := s.try(ctx, Step{Phase: PhaseProof}, s.badWithout(s.causes), nil)
		if err != nil {
			return err
		}
		if rest.Healthy {
			return s.dropNeedless(ctx)
		}
		symptom = rest.Failures[0]
		if len(s.causes) == maxCauses || len(s.suspects()) == 0 {
			s.report.Left = &symptom
			return nil
		}
		good, err := s.expect(ctx, rest)
		if err != nil {
			return err
		}
		if !good.Healthy { // watched for longer, the good config has this problem as well
			s.report.Left = &symptom
			return nil
		}
	}
}

// suspects returns the changes that can be tested and are not part of a cause yet.
func (s *Session) suspects() []delta.Change {
	return slices.DeleteFunc(s.compared.Changes(), func(c delta.Change) bool {
		return s.ignored[c.ID] || partOf(s.causes, c.ID)
	})
}

// locate narrows the suspects down to a smallest group that causes the failure. All of them
// together are known to cause it, none of them is the good config. When it is stopped, it
// returns the smallest group it knows.
func (s *Session) locate(ctx context.Context, symptom verdict.Failure) (Cause, error) {
	cause := Cause{Symptom: symptom, Changes: s.suspects()}
	narrowed := func(left int) {
		if n := len(cause.Narrowed); n == 0 || left < cause.Narrowed[n-1] {
			cause.Narrowed = append(cause.Narrowed, left)
		}
	}
	narrowed(len(cause.Changes))
	weight := func(c delta.Change) float64 { return suspect.Weight(c, symptom) }
	// alongside returns a test that always has the fixed changes in the config, too.
	alongside := func(fixed []delta.Change) reduce.Test[delta.Change] {
		return func(ctx context.Context, subset []delta.Change) (bool, error) {
			step := Step{Phase: PhaseSearch, Trying: len(subset) + len(fixed), Suspects: cause.Narrowed[len(cause.Narrowed)-1]}
			for _, c := range slices.Concat(subset, fixed) {
				step.Change = nameOf(c)
			}
			result, err := s.try(ctx, step, s.compared.With(ids(subset, fixed)...), &symptom)
			fails := err == nil && shows(result, symptom)
			if fails {
				narrowed(step.Trying)
			}
			return fails, err
		}
	}

	if top, ok := standsOut(cause.Changes, weight); ok {
		alone := []delta.Change{top}
		fails, err := alongside(nil)(ctx, alone)
		if err != nil {
			return cause, err
		}
		if fails {
			cause.Changes = alone
		}
	}
	var err error
	if cause.Changes, err = reduce.Minimize(ctx, cause.Changes, weight, alongside(nil)); err != nil {
		return cause, err
	}

	// Look inside the blocks that are left: often one line of them is enough.
	for {
		i := slices.IndexFunc(cause.Changes, func(c delta.Change) bool { return c.Splittable && !s.whole[c.ID] })
		if i < 0 {
			break
		}
		block, before := cause.Changes[i], s.compared
		others := slices.Delete(slices.Clone(cause.Changes), i, i+1)
		s.compared = before.Split(block.ID)
		parts := slices.DeleteFunc(s.compared.Changes(), func(c delta.Change) bool {
			return slices.ContainsFunc(before.Changes(), func(old delta.Change) bool { return old.ID == c.ID })
		})
		needed, err := reduce.Minimize(ctx, parts, weight, alongside(others))
		if len(needed) == len(parts) { // easier to read in one piece
			s.compared = before
			s.whole[block.ID] = true
		} else {
			cause.Changes = slices.Insert(others, i, needed...)
		}
		if err != nil {
			return cause, err
		}
	}

	// Several changes only count as one cause when none of them can be left out. Most of that
	// is known by now. But a run that failed in some other way gets a second chance here: a
	// machine that is out of memory can break an app in ways that it normally does not break,
	// and then a change that is enough on its own looks harmless.
	for i := 0; i < len(cause.Changes) && len(cause.Changes) > 1; i++ {
		rest := slices.Delete(slices.Clone(cause.Changes), i, i+1)
		s.forgetOther(s.compared.With(ids(rest)...), symptom)
		fails, err := alongside(nil)(ctx, rest)
		if err != nil {
			return cause, err
		}
		if fails {
			cause.Changes, i = rest, -1
		}
	}
	return cause, nil
}

// nameOf names a change in a few words.
func nameOf(c delta.Change) string {
	if len(c.Path) == 0 {
		return c.Object.String()
	}
	return c.Path.End(38)
}

// standsOut returns the change that is much more suspicious than all others, if there is one.
// Trying it alone costs one experiment and often is the last one needed.
func standsOut(changes []delta.Change, weight func(delta.Change) float64) (delta.Change, bool) {
	var top delta.Change
	var first, second float64
	for _, c := range changes {
		switch w := weight(c); {
		case w > first:
			top, first, second = c, w, first
		case w > second:
			second = w
		}
	}
	return top, len(changes) > 2 && first >= 5*second
}

// dropNeedless removes causes that do not break the bad config on their own. They come from
// half-changed configs, which can fail in ways that no real config does.
func (s *Session) dropNeedless(ctx context.Context) error {
	for i := 0; i < len(s.causes) && len(s.causes) > 1; {
		others := slices.Delete(slices.Clone(s.causes), i, i+1)
		alone, err := s.try(ctx, Step{Phase: PhaseProof}, s.badWithout(others), nil)
		if err != nil {
			return err
		}
		if alone.Healthy {
			s.causes = others
			continue
		}
		s.causes[i].Symptom = alone.Failures[0]
		i++
	}
	return nil
}

func ids(groups ...[]delta.Change) []string {
	var all []string
	for _, group := range groups {
		for _, change := range group {
			all = append(all, change.ID)
		}
	}
	return all
}
