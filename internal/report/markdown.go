package report

import (
	"fmt"
	"strings"

	"github.com/mella7/kubisect/internal/engine"
)

// Markdown writes the report for an issue or a pull request.
func (d Document) Markdown() string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	failure := func(f Failure) {
		line("%s:", f.Title)
		line("")
		fence(&b, "", evidence(f))
	}

	line("### kubisect: %s", d.Summary)
	line("")
	for _, c := range d.Suspects {
		line("- `%s`", c)
	}
	if len(d.Suspects) > 0 {
		line("")
	}
	if len(d.Causes) == 0 && d.Symptom != nil {
		failure(*d.Symptom)
	}
	for i, cause := range d.Causes {
		if len(d.Causes) > 1 {
			line("#### Cause %d", i+1)
			line("")
		}
		for _, c := range cause.Changes {
			line("**`%s`**", strings.TrimSpace(c.Object+" "+c.Path))
			line("")
			if c.Path == "" {
				line("%s", presence(c))
				line("")
				continue
			}
			var diff []string
			for _, text := range show(c.Good) {
				diff = append(diff, "- "+text)
			}
			for _, text := range show(c.Bad) {
				diff = append(diff, "+ "+text)
			}
			fence(&b, "diff", diff)
		}
		if len(cause.Changes) > 1 {
			line("Only together: leave one out, and this failure does not happen.")
			line("")
		}
		failure(cause.Symptom)
		if len(cause.Fixes) > 0 {
			line("| Fix | Result | Lines | Security |")
			line("|---|---|---|---|")
			for _, f := range cause.Fixes {
				result, security := "works", "same"
				switch {
				case f.Refused != "":
					result = "not tried: " + f.Refused
				case !f.Works && f.Failure != nil:
					result = "fails: " + f.Failure.Title
				}
				if len(f.LessSecure) > 0 {
					security = strings.Join(f.LessSecure, "<br>")
				}
				line("| %s | %s | %d | %s |", cell(f.Title), cell(result), f.Lines, cell(security))
			}
			line("")
		}
	}
	if d.Patch != "" {
		line("Best fix:")
		line("")
		fence(&b, "diff", strings.Split(strings.TrimSuffix(d.Patch, "\n"), "\n"))
	}
	if d.StillWrong != nil {
		line("Still wrong, even without the causes above:")
		line("")
		failure(*d.StillWrong)
	}
	for _, hint := range d.Hints {
		line("- %s", hint)
	}
	if len(d.Hints) > 0 {
		line("")
	}
	if d.Status == engine.Found {
		breaks, works := proof(d.Causes)
		line("Shown in a real cluster: %s breaks, and %s works.", breaks, works)
	}
	if d.Experiments > 0 {
		line("%s", d.effort())
	}
	if len(d.Untestable)+len(d.Notes) > 0 {
		line("")
		line("<details><summary>What the test cluster cannot tell</summary>")
		line("")
		for _, c := range d.Untestable {
			line("- not tested: `%s`", c)
		}
		for _, note := range d.Notes {
			line("- %s", note)
		}
		line("")
		line("</details>")
	}
	return b.String()
}

// fence writes a code block that its own content cannot end.
func fence(b *strings.Builder, language string, content []string) {
	ticks := "```"
	for strings.Contains(strings.Join(content, "\n"), ticks) {
		ticks += "`"
	}
	fmt.Fprintf(b, "%s%s\n%s\n%s\n\n", ticks, language, strings.Join(content, "\n"), ticks)
}

func cell(text string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ").Replace(text)
}
