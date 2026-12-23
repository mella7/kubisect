// Package report turns the outcome of a search into text, Markdown and JSON.
//
// Everything that is printed goes through New, which hides the secrets. The formats only see
// the Document that comes out of it.
package report

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/fix"
	"github.com/mella7/kubisect/internal/lines"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/verdict"
)

// Document is a report that is safe to show. Its JSON form is what "-o json" prints.
type Document struct {
	Status  engine.Status `json:"status"`
	Summary string        `json:"summary"`
	// Differences between the two configs, and how many of them the sandbox could test.
	Differences int     `json:"differences"`
	Testable    int     `json:"testable"`
	Experiments int     `json:"experiments"`
	Seconds     float64 `json:"seconds"`

	Symptom    *Failure `json:"symptom,omitempty"`
	Causes     []Cause  `json:"causes,omitempty"`
	Suspects   []Change `json:"suspects,omitempty"`
	StillWrong *Failure `json:"stillWrong,omitempty"`
	Untestable []Change `json:"untestable,omitempty"`
	Notes      []string `json:"notes,omitempty"`
	Hints      []string `json:"hints,omitempty"`
	// Patch puts the best fixes into the bad config.
	Patch string `json:"patch,omitempty"`
}

// Failure is what went wrong.
type Failure struct {
	Title string `json:"title"`
	verdict.Failure
}

// Change is one difference between the good and the bad config.
type Change struct {
	Object string   `json:"object"`
	Path   string   `json:"path,omitempty"`
	Op     delta.Op `json:"op"`
	Good   any      `json:"good,omitempty"`
	Bad    any      `json:"bad,omitempty"`
}

// Cause is a group of changes that breaks the app.
type Cause struct {
	Changes  []Change `json:"changes"`
	Symptom  Failure  `json:"symptom"`
	Narrowed []int    `json:"narrowed,omitempty"`
	Fixes    []Fix    `json:"fixes,omitempty"`
}

// Fix is a repair that was tried.
type Fix struct {
	Title string `json:"title"`
	Works bool   `json:"works"`
	// Undo is set when the fix takes the change back.
	Undo bool `json:"undo,omitempty"`
	// Refused says why the fix was not tried.
	Refused string `json:"refused,omitempty"`
	// Failure is what was still wrong with it.
	Failure *Failure `json:"failure,omitempty"`
	// LessSecure lists what the fix gives up.
	LessSecure []string `json:"lessSecure,omitempty"`
	Lines      int      `json:"lines"`
}

// New makes a report safe to show.
func New(r *engine.Report, hide *redact.Redactor) Document {
	v := view{hide}
	d := Document{
		Status: r.Status, Differences: r.Differences, Testable: r.Differences - len(r.Untestable),
		Experiments: r.Runs, Seconds: math.Round(r.Took.Seconds()*10) / 10,
		Symptom: v.failure(r.Symptom), StillWrong: v.failure(r.Left),
		Suspects: v.changes(r.Suspects), Untestable: v.changes(r.Untestable), Hints: hints(r),
	}
	for _, note := range r.Notes {
		d.Notes = append(d.Notes, hide.Text(note))
	}
	for _, cause := range r.Causes {
		c := Cause{Changes: v.changes(cause.Changes), Symptom: *v.failure(&cause.Symptom), Narrowed: cause.Narrowed}
		for _, tried := range cause.Fixes {
			c.Fixes = append(c.Fixes, v.fix(tried))
		}
		d.Causes = append(d.Causes, c)
	}
	if r.Fixed != nil {
		d.Patch = Patch(r.Bad, r.Fixed, hide)
	}
	d.Summary = summary(d)
	if r.Status == engine.Found && r.Interrupted {
		d.Summary += " Stopped before all fixes were tested."
	}
	return d
}

// NewFix makes one tried fix safe to show.
func NewFix(tried fix.Tried, hide *redact.Redactor) Fix { return view{hide}.fix(tried) }

// Changes makes differences safe to show.
func Changes(changes []delta.Change, hide *redact.Redactor) []Change {
	return view{hide}.changes(changes)
}

// Patch writes what a fix changes as a unified diff, one part per object.
func Patch(before, after *manifest.Set, hide *redact.Redactor) string {
	var out strings.Builder
	compare := func(key manifest.Key) {
		was, _ := before.Get(key)
		is, _ := after.Get(key)
		out.WriteString(lines.Unified(key.String(), hide.Object(was).YAML(), hide.Object(is).YAML(), 3))
	}
	for _, o := range before.Objects {
		compare(o.Key)
	}
	for _, o := range after.Objects {
		if _, inBoth := before.Get(o.Key); !inBoth {
			compare(o.Key)
		}
	}
	return out.String()
}

type view struct{ hide *redact.Redactor }

func (v view) failure(f *verdict.Failure) *Failure {
	if f == nil {
		return nil
	}
	shown := Failure{Title: f.Title(), Failure: *f}
	shown.Message = v.hide.Text(f.Message)
	shown.Log = nil
	for _, line := range f.Log {
		shown.Log = append(shown.Log, v.hide.Text(line))
	}
	return &shown
}

func (v view) changes(changes []delta.Change) []Change {
	var all []Change
	for _, c := range changes {
		good, bad := v.hide.Change(c)
		if len(c.Path) == 0 { // the whole object, its name says enough
			good, bad = nil, nil
		}
		all = append(all, Change{Object: c.Object.String(), Path: c.Path.Short(), Op: c.Op, Good: good, Bad: bad})
	}
	return all
}

func (v view) fix(tried fix.Tried) Fix {
	f := Fix{
		Title: v.hide.Text(tried.Title), Works: tried.Works, Undo: tried.Undo,
		Failure: v.failure(tried.Failure), LessSecure: tried.Weaker, Lines: tried.Lines,
	}
	if tried.Refused != nil {
		f.Refused = tried.Refused.Error()
	}
	return f
}

// summary says in one or two sentences how the search ended.
func summary(d Document) string {
	switch d.Status {
	case engine.Identical:
		return "The two configs are the same."
	case engine.Untestable:
		return fmt.Sprintf("The %s cannot be tested in a one-node cluster.", Count(d.Differences, "difference"))
	case engine.BadWorks:
		return "The bad config works in the test cluster."
	case engine.GoodFails:
		return "The good config does not work in the test cluster: " + d.Symptom.Title + "."
	case engine.Found:
		broken := 0
		for _, cause := range d.Causes {
			broken += len(cause.Changes)
		}
		text := fmt.Sprintf("%d of %s breaks the app", broken, Count(d.Differences, "difference"))
		if broken > 1 {
			text = fmt.Sprintf("%d of %s break the app", broken, Count(d.Differences, "difference"))
		}
		if len(d.Causes) > 1 {
			text += fmt.Sprintf(", for %d separate reasons", len(d.Causes))
		}
		return text + "."
	}
	among := fmt.Sprintf("is among %d of %s.", len(d.Suspects), Count(d.Differences, "difference"))
	switch {
	case len(d.Causes) > 0 && len(d.Suspects) > 0:
		return fmt.Sprintf("Stopped early with %s found, the next one %s", Count(len(d.Causes), "cause"), among)
	case d.StillWrong != nil:
		return fmt.Sprintf("Stopped with %s found, and there is more.", Count(len(d.Causes), "cause"))
	case len(d.Causes) > 0:
		return fmt.Sprintf("Stopped early, with %s found and the proof not complete.", Count(len(d.Causes), "cause"))
	case len(d.Suspects) > 0:
		return "Stopped early, the cause " + among
	}
	return "Stopped before anything was found."
}

// hints say what to try next when there is no answer.
func hints(r *engine.Report) []string {
	switch r.Status {
	case engine.BadWorks:
		return []string{
			"If the app runs but does the wrong thing, say how to tell with --check 'curl ...'.",
			"If it breaks only after a while, watch it for longer with --watch 5m.",
			"If it needs the network outside of the cluster, allow that with --allow-egress.",
		}
	case engine.GoodFails:
		if r.Symptom.Class == verdict.Image {
			return []string{"Run \"docker pull\" for the image first. Images that your Docker has are copied into the test cluster."}
		}
		return []string{
			"If the app needs something that is not in the files, such as a database, add it to both sides with --with FILE.",
			"If it needs the network outside of the cluster, allow that with --allow-egress.",
			"If it needs more time to start, give it that with --timeout 5m.",
		}
	}
	return nil
}

// Count writes "1 change" or "2 changes".
func Count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// evidence is the part of a failure that says why: Kubernetes' reason, and the lines of the
// log that look like errors, or its last ones.
func evidence(f Failure) []string {
	var lines []string
	for _, line := range append([]string{strings.TrimRight(f.Message, ": ")}, verdict.Telling(f.Log)...) {
		if line != "" && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return lines
}

// show writes a value for one line, or for several when it does not fit.
func show(value any) []string {
	switch value := value.(type) {
	case nil:
		return []string{"(not set)"}
	case map[string]any:
		return clip(strings.Split(strings.TrimSuffix(manifest.Object{Body: value}.YAML(), "\n"), "\n"))
	case []any:
		text := manifest.Object{Body: map[string]any{"list": value}}.YAML()
		_, text, _ = strings.Cut(text, "\n")
		return clip(strings.Split(strings.TrimSuffix(text, "\n"), "\n"))
	}
	return clip(strings.Split(strings.TrimSuffix(fmt.Sprint(cmp.Or(value, any(`""`))), "\n"), "\n"))
}

func clip(all []string) []string {
	const most = 12
	if len(all) > most {
		return append(slices.Clone(all[:most-1]), fmt.Sprintf("... %d more lines", len(all)-most+1))
	}
	return all
}
