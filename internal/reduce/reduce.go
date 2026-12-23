// Package reduce finds the few items in a long list that make something fail.
//
// It works like git bisect, for sets instead of a history. The items are put in a row, most
// suspicious first, and the shortest failing beginning of that row is found by halving. Its
// last item is needed. That one is kept, and the search goes on among the items before it,
// until the kept ones fail on their own.
//
// How suspicious an item is, is a guess of the caller. A good guess finds the answer in one or
// two runs, a bad one only costs time. The answer never depends on it.
//
// The package knows nothing about Kubernetes.
package reduce

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
)

// Test tells whether a subset fails in the way being looked for. A subset that is invalid, or
// that fails in some other way, does not. An error stops the search.
type Test[T any] func(ctx context.Context, subset []T) (fails bool, err error)

// Minimize returns a smallest subset that still fails: take any one item away and it no
// longer does. The caller must already know that the full list fails and that the empty list
// passes, neither is run again.
//
// When test returns an error, the smallest failing subset found so far is returned with it.
func Minimize[T any](ctx context.Context, items []T, weight func(T) float64, test Test[T]) ([]T, error) {
	s := search{
		weights: make([]float64, len(items)),
		seen:    map[string]bool{},
		run:     func(subset []int) (bool, error) { return test(ctx, pick(items, subset)) },
	}
	suspects := make([]int, len(items))
	for i, item := range items {
		suspects[i] = i
		s.weights[i] = max(weight(item), 1e-6)
	}
	slices.SortStableFunc(suspects, func(a, b int) int { return cmp.Compare(s.weights[b], s.weights[a]) })

	left, err := s.minimize(suspects)
	return pick(items, left), err
}

type search struct {
	weights []float64
	seen    map[string]bool // whether a subset fails, for those that were run
	run     func([]int) (bool, error)
}

// minimize always knows that the needed items fail together with the suspects.
func (s *search) minimize(suspects []int) ([]int, error) {
	var needed []int
	for len(suspects) > 0 {
		if len(needed) > 0 {
			if enough, err := s.fails(needed); err != nil {
				return slices.Concat(needed, suspects), err
			} else if enough {
				break
			}
		}
		// The needed items fail with this many suspects, and do not with that many.
		failing, passing := len(suspects), 0
		for failing-passing > 1 {
			middle := s.middle(suspects, passing, failing)
			fails, err := s.fails(slices.Concat(needed, suspects[:middle]))
			switch {
			case err != nil:
				return slices.Concat(needed, suspects[:failing]), err
			case fails:
				failing = middle
			default:
				passing = middle
			}
		}
		needed = append(needed, suspects[failing-1])
		suspects = suspects[:failing-1]
	}
	return s.confirm(needed)
}

// middle returns how many suspects to try next, so that half of the suspicion is on them.
func (s *search) middle(suspects []int, passing, failing int) int {
	var total, sum float64
	for _, i := range suspects[passing:failing] {
		total += s.weights[i]
	}
	for n := passing + 1; n < failing-1; n++ {
		sum += s.weights[suspects[n-1]]
		if sum+s.weights[suspects[n]]/2 >= total/2 {
			return n
		}
	}
	return failing - 1
}

// confirm tries the needed items without each one of them. When adding items can also repair
// something, one that was needed among many may not be needed among the few that are left.
func (s *search) confirm(needed []int) ([]int, error) {
	for i := 0; i < len(needed) && len(needed) > 1; i++ {
		rest := slices.Delete(slices.Clone(needed), i, i+1)
		fails, err := s.fails(rest)
		if err != nil {
			return needed, err
		}
		if fails {
			needed, i = rest, -1
		}
	}
	return needed, nil
}

func (s *search) fails(subset []int) (bool, error) {
	var key strings.Builder
	for _, i := range slices.Sorted(slices.Values(subset)) {
		key.WriteString(strconv.Itoa(i) + ",")
	}
	fails, known := s.seen[key.String()]
	if !known {
		var err error
		if fails, err = s.run(subset); err != nil {
			return false, err
		}
		s.seen[key.String()] = fails
	}
	return fails, nil
}

// pick returns the chosen items in their original order.
func pick[T any](items []T, chosen []int) []T {
	picked := make([]T, 0, len(chosen))
	for _, i := range slices.Sorted(slices.Values(chosen)) {
		picked = append(picked, items[i])
	}
	return picked
}
