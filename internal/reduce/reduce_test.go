package reduce

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
)

func upTo(n int) []int {
	items := make([]int, n)
	for i := range items {
		items[i] = i
	}
	return items
}

func containsAll(have, want []int) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// failsWith builds a test that fails when all items of any one of the sets are present.
func failsWith(sets ...[]int) func([]int) bool {
	return func(subset []int) bool {
		for _, set := range sets {
			if containsAll(subset, set) {
				return true
			}
		}
		return false
	}
}

func even(int) float64 { return 1 }

func minimize(t *testing.T, items []int, weight func(int) float64, check func([]int) bool) (found []int, runs int) {
	t.Helper()
	found, err := Minimize(context.Background(), items, weight, func(_ context.Context, subset []int) (bool, error) {
		runs++
		return check(subset), nil
	})
	if err != nil {
		t.Fatalf("Minimize: %v", err)
	}
	return found, runs
}

func TestFindsTheOneItemThatMatters(t *testing.T) {
	for _, culprit := range []int{0, 1, 69, 70, 97, 139} {
		found, _ := minimize(t, upTo(140), even, failsWith([]int{culprit}))
		if !slices.Equal(found, []int{culprit}) {
			t.Errorf("culprit %d: found %v", culprit, found)
		}
	}
}

func TestFindsItemsThatOnlyFailTogether(t *testing.T) {
	want := []int{12, 88}
	found, _ := minimize(t, upTo(140), even, failsWith(want))
	if !slices.Equal(found, want) {
		t.Errorf("found %v, want %v", found, want)
	}
}

// One run halves the suspects, and one more shows that the culprit fails on its own.
func TestSingleCulpritNeedsLogarithmicRuns(t *testing.T) {
	limit := int(math.Ceil(math.Log2(140))) + 1
	for culprit := range 140 {
		_, runs := minimize(t, upTo(140), even, failsWith([]int{culprit}))
		if runs > limit {
			t.Errorf("culprit %d took %d runs, limit is %d", culprit, runs, limit)
		}
	}
}

func TestEveryFurtherCulpritCostsTheSame(t *testing.T) {
	limit := 3 * (int(math.Ceil(math.Log2(140))) + 2)
	for seed := range int64(100) {
		culprits := rand.New(rand.NewSource(seed)).Perm(140)[:3]
		_, runs := minimize(t, upTo(140), even, failsWith(culprits))
		if runs > limit {
			t.Errorf("culprits %v took %d runs, limit is %d", culprits, runs, limit)
		}
	}
}

func TestGoodGuessNeedsOneRun(t *testing.T) {
	guess := func(i int) float64 {
		if i == 97 {
			return 500
		}
		return 1
	}
	found, runs := minimize(t, upTo(140), guess, failsWith([]int{97}))
	if !slices.Equal(found, []int{97}) || runs != 1 {
		t.Errorf("found %v in %d runs, want [97] in 1", found, runs)
	}
}

func TestWrongGuessStillFindsTheCulprit(t *testing.T) {
	guess := func(i int) float64 {
		if i == 3 {
			return 500
		}
		return 1
	}
	found, _ := minimize(t, upTo(140), guess, failsWith([]int{97}))
	if !slices.Equal(found, []int{97}) {
		t.Errorf("found %v, want [97]", found)
	}
}

// A volume mount is invalid without its volume. The mount causes the failure, but it can
// only be shown to do so together with the volume, so both must be reported.
func TestKeepsItemsTheCulpritDependsOn(t *testing.T) {
	const volume, mount = 20, 31
	found, _ := minimize(t, upTo(40), even, failsWith([]int{volume, mount}))
	if !slices.Equal(found, []int{volume, mount}) {
		t.Errorf("found %v, want [%d %d]", found, volume, mount)
	}
}

func TestNeverRunsTheSameSubsetTwice(t *testing.T) {
	seen := map[string]bool{}
	minimize(t, upTo(60), even, func(subset []int) bool {
		sorted := slices.Sorted(slices.Values(subset))
		key := fmt.Sprint(sorted)
		if seen[key] {
			t.Errorf("subset %v was run twice", sorted)
		}
		seen[key] = true
		return failsWith([]int{4, 40, 41})(subset)
	})
}

// Whatever the oracle looks like, the result must fail, and must stop failing when any one
// item is taken away. The weights are random: they may change the speed, never the promise.
func TestResultAlwaysFailsAndIsMinimal(t *testing.T) {
	for seed := range int64(400) {
		rng := rand.New(rand.NewSource(seed))
		n := 2 + rng.Intn(50)
		var sets [][]int
		for range 1 + rng.Intn(3) {
			set := rng.Perm(n)[:1+rng.Intn(min(4, n))]
			sets = append(sets, set)
		}
		broken := failsWith(sets...)
		flaw := rng.Intn(n)
		check := func(subset []int) bool {
			// Some subsets of the failing ones are invalid and say nothing.
			invalid := len(subset) < n && len(subset)%7 == 3 && slices.Contains(subset, flaw)
			return !invalid && broken(subset)
		}
		weights := make([]float64, n)
		for i := range weights {
			weights[i] = rng.Float64() * 10
		}
		found, _ := minimize(t, upTo(n), func(i int) float64 { return weights[i] }, check)
		if !check(found) {
			t.Fatalf("seed %d: result %v does not fail (sets %v)", seed, found, sets)
		}
		for i := range found {
			without := slices.Delete(slices.Clone(found), i, i+1)
			if len(without) > 0 && check(without) {
				t.Fatalf("seed %d: result %v is not minimal, %v fails too", seed, found, without)
			}
		}
	}
}

func TestReturnsBestSoFarWhenStopped(t *testing.T) {
	stop := errors.New("out of time")
	runs := 0
	check := failsWith([]int{97})
	found, err := Minimize(context.Background(), upTo(140), even, func(_ context.Context, subset []int) (bool, error) {
		runs++
		if runs > 6 {
			return false, stop
		}
		return check(subset), nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("err = %v, want %v", err, stop)
	}
	if len(found) >= 140 || !slices.Contains(found, 97) {
		t.Errorf("best so far = %v, want a smaller set that still has 97", found)
	}
}
