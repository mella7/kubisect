//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/lab"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/posture"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/report"
	"github.com/mella7/kubisect/internal/sandbox"
)

// box is one cluster for all examples.
var box *sandbox.Sandbox

func TestMain(m *testing.M) {
	var err error
	box, err = sandbox.Open(context.Background(), sandbox.Options{
		Name:      "kubisect-e2e",
		NodeImage: os.Getenv("KUBISECT_NODE_IMAGE"),
		Keep:      os.Getenv("KUBISECT_KEEP") != "",
		Log:       func(line string) { fmt.Println("sandbox:", line) },
	})
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	code := m.Run()
	if err := box.Close(); err != nil {
		fmt.Println("close:", err)
		code = 1
	}
	os.Exit(code)
}

func TestExamplesAreSolved(t *testing.T) {
	var table []string
	for _, e := range examples(t) {
		t.Run(e.name, func(t *testing.T) {
			l := lab.New(box, lab.Options{Check: e.Check, Engine: engine.Options{Fix: true, MaxRuns: 100}})
			session := l.Start(t.Context(), e.good, e.bad, func(s engine.Step) {
				if s.Done {
					t.Logf("%3d  %-72s %-18s %5.1fs", s.Run, s.Describe(), s.Outcome, s.Took.Seconds())
				}
			})
			result, err := session.Find(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Log("\n" + report.New(result, redact.New(e.good, e.bad)).Text(false))
			cause, fixed := foundCauses(result, e), foundFixes(result, e)
			table = append(table, fmt.Sprintf("| %s | %d | %v | %v | %d | %s |", e.name, result.Differences, cause, fixed, result.Runs, result.Took.Round(time.Second)))
			if !cause {
				t.Errorf("status %s, want the causes %q", result.Status, e.Causes)
			}
			if !fixed {
				t.Errorf("want the fixes %q", e.Fixes)
			}
		})
	}
	fmt.Println("| example | differences | cause | fix | experiments | time |\n|---|---|---|---|---|---|")
	for _, line := range table {
		fmt.Println(line)
	}
}

func foundCauses(result *engine.Report, e example) bool {
	if result.Status != engine.Found || len(result.Causes) != len(e.Causes) {
		return false
	}
	for _, want := range e.Causes {
		if !slices.ContainsFunc(result.Causes, func(cause engine.Cause) bool {
			if len(cause.Changes) != len(want) {
				return false
			}
			for i, c := range cause.Changes {
				if !matches(c, want[i]) {
					return false
				}
			}
			return true
		}) {
			return false
		}
	}
	return true
}

// foundFixes tells whether the best fixes are the expected ones, and work together without
// giving up anything that the good config has.
func foundFixes(result *engine.Report, e example) bool {
	good := e.good.Clone()
	manifest.Align(good, e.bad.Clone())
	if result.Fixed == nil || len(posture.Weaker(good, result.Fixed)) > 0 {
		return false
	}
	for _, want := range e.Fixes {
		if !slices.ContainsFunc(result.Causes, func(cause engine.Cause) bool {
			return cause.Fixes[0].Title == want && cause.Fixes[0].Works
		}) {
			return false
		}
	}
	return true
}
