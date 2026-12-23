package report

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/engine"
)

const (
	bold   = "1"
	dim    = "2"
	red    = "31"
	green  = "32"
	yellow = "33"
)

// paper collects text, in colors when they are wanted.
type paper struct {
	strings.Builder
	colors bool
}

func (p *paper) paint(color, text string) string {
	if !p.colors || text == "" {
		return text
	}
	return "\x1b[" + color + "m" + text + "\x1b[0m"
}

func (p *paper) line(format string, args ...any) { fmt.Fprintf(p, format+"\n", args...) }

func (p *paper) heading(name, rest string) {
	if p.Len() > 0 {
		p.line("")
	}
	p.line("%s", strings.TrimRight(p.paint(bold, name)+"   "+rest, " "))
	p.line("")
}

// Text writes the report for a terminal.
func (d Document) Text(colors bool) string {
	p := &paper{colors: colors}
	switch d.Status {
	case engine.Found:
		p.causes(d)
		p.proof(d.Causes)
		p.fixes(d)
	case engine.Stopped:
		p.heading("RESULT", d.Summary)
		for _, c := range d.Suspects {
			p.line("  %s", c)
		}
		if d.Symptom != nil && len(d.Causes) == 0 {
			p.line("")
			p.failure(*d.Symptom)
		}
		p.causes(d)
		if d.StillWrong != nil {
			p.heading("STILL WRONG", "even without the causes above")
			p.failure(*d.StillWrong)
		}
	default:
		p.heading("RESULT", d.Summary)
		if d.Symptom != nil {
			p.failure(*d.Symptom)
		}
	}
	if len(d.Hints) > 0 {
		p.heading("WHAT TO TRY", "")
		for _, hint := range d.Hints {
			p.line("  %s", hint)
		}
	}
	if d.Experiments > 0 {
		p.line("")
		p.line("%s", p.paint(dim, d.effort()))
	}
	if n := len(d.Untestable); n > 0 {
		p.line("")
		they := "they make"
		if n == 1 {
			they = "it makes"
		}
		p.line("%s not tested, because %s no difference in a one-node cluster:", Count(n, "change"), they)
		for _, line := range byObject(d.Untestable) {
			p.line("  %s", line)
		}
	}
	if len(d.Notes) > 0 {
		p.line("")
		p.line("How the test cluster differs from a real one:")
		for _, note := range d.Notes {
			p.line("  %s", note)
		}
	}
	return strings.TrimRight(blankLines.ReplaceAllString(p.String(), "\n\n"), "\n") + "\n"
}

var blankLines = regexp.MustCompile(`\n{3,}`)

func (p *paper) causes(d Document) {
	for i, cause := range d.Causes {
		name, rest := "CAUSE", d.Summary
		if len(d.Causes) > 1 {
			name = fmt.Sprintf("CAUSE %d", i+1)
		}
		if i > 0 || d.Status == engine.Stopped {
			rest = ""
		}
		p.heading(name, rest)
		for _, c := range cause.Changes {
			p.change(c)
		}
		if len(cause.Changes) > 1 {
			p.line("  Only together: leave one out, and this failure does not happen.")
			p.line("")
		}
		p.failure(cause.Symptom)
	}
}

func (p *paper) fixes(d Document) {
	for i, cause := range d.Causes {
		if len(cause.Fixes) == 0 {
			continue
		}
		rest := "1 fix"
		if len(d.Causes) > 1 {
			rest += fmt.Sprintf(" for cause %d", i+1)
		}
		if n := len(cause.Fixes); n > 1 {
			rest = fmt.Sprintf("%d fixes%s, best first", n, strings.TrimPrefix(rest, "1 fix"))
		}
		p.heading("TESTED", rest)
		for _, f := range cause.Fixes {
			p.fix(f)
		}
	}
	if d.Patch != "" {
		p.heading("BEST FIX", "")
		for line := range strings.Lines(d.Patch) {
			line = strings.TrimSuffix(line, "\n")
			color := ""
			switch {
			case strings.HasPrefix(line, "---"), strings.HasPrefix(line, "+++"):
				color = bold
			case strings.HasPrefix(line, "@@"):
				color = dim
			case strings.HasPrefix(line, "+"):
				color = green
			case strings.HasPrefix(line, "-"):
				color = red
			}
			if color != "" {
				line = p.paint(color, line)
			}
			p.line("  %s", line)
		}
	}
}

func (p *paper) change(c Change) {
	p.line("  %s", p.paint(bold, strings.TrimSpace(c.Object+" "+c.Path)))
	if c.Path == "" {
		p.line("    %s", presence(c))
		p.line("")
		return
	}
	for _, side := range []struct {
		name  string
		value any
		color string
	}{{"good:", c.Good, green}, {"bad: ", c.Bad, red}} {
		for i, text := range show(side.value) {
			name := side.name
			if i > 0 {
				name = "     "
			}
			p.line("    %s %s", name, p.paint(side.color, text))
		}
	}
	p.line("")
}

func presence(c Change) string {
	if c.Op == delta.Add {
		return "only in the bad config"
	}
	return "missing in the bad config"
}

func (p *paper) failure(f Failure) {
	p.line("  %s", p.paint(red, f.Title))
	for _, line := range evidence(f) {
		p.line("  %s %s", p.paint(dim, "|"), line)
	}
}

func (p *paper) proof(causes []Cause) {
	p.heading("PROOF", "both ways, in a real cluster")
	breaks, works := proof(causes)
	p.line("  %s  %s", p.paint(red, "breaks"), breaks)
	p.line("  %s   %s", p.paint(green, "works"), works)
}

// proof says which configs were run to be sure.
func proof(causes []Cause) (breaks, works string) {
	switch {
	case len(causes) > 1:
		return "the bad config with any one of them left", "the bad config without all of them"
	case len(causes[0].Changes) > 1:
		return "the good config with only these changes", "the bad config without them"
	}
	return "the good config with only this change", "the bad config without this change"
}

// Text writes a fix for a terminal, without colors.
func (f Fix) Text() string {
	p := &paper{}
	p.fix(f)
	return p.String()
}

func (p *paper) fix(f Fix) {
	switch {
	case f.Refused != "":
		p.line("  %s  %s", p.paint(yellow, "refused"), f.Title)
		p.line("           %s", f.Refused)
	case f.Works:
		p.line("  %s    %s  %s", p.paint(green, "works"), f.Title, p.paint(dim, "("+Count(f.Lines, "line")+")"))
	default:
		p.line("  %s    %s", p.paint(red, "fails"), f.Title)
		if f.Failure != nil {
			p.line("           %s", f.Failure.Title)
			for _, line := range evidence(*f.Failure) {
				p.line("           %s %s", p.paint(dim, "|"), line)
			}
		}
	}
	for _, loss := range f.LessSecure {
		p.line("           %s %s", p.paint(yellow, "less secure:"), loss)
	}
}

// effort says what the answer took.
func (d Document) effort() string {
	took := time.Duration(d.Seconds * float64(time.Second)).Round(time.Second)
	text := fmt.Sprintf("%s in %s.", Count(d.Experiments, "experiment"), took)
	if len(d.Causes) == 1 && len(d.Causes[0].Narrowed) > 1 {
		var sizes []string
		for _, n := range d.Causes[0].Narrowed {
			sizes = append(sizes, fmt.Sprint(n))
		}
		text += " Suspects: " + strings.Join(sizes, " > ") + "."
	}
	return text
}

// byObject lists where the changes are, one line per object.
func byObject(changes []Change) []string {
	var lines []string
	var last string
	for _, c := range changes {
		switch {
		case c.Path == "":
			lines = append(lines, c.String())
		case c.Object == last:
			lines[len(lines)-1] += ", " + c.Path
		default:
			lines = append(lines, c.Object+" "+c.Path)
		}
		last = c.Object
	}
	return lines
}

// String writes a change in one line, with its values when they are short.
func (c Change) String() string {
	place := strings.TrimSpace(c.Object + " " + c.Path)
	good, bad := show(c.Good), show(c.Bad)
	switch {
	case c.Path == "":
		return place + " (" + presence(c) + ")"
	case c.Op == delta.Reorder:
		return place + " (order)"
	case !isBlock(c.Good) && !isBlock(c.Bad) && len(good) == 1 && len(bad) == 1 && len(good[0])+len(bad[0]) <= 80:
		return place + " (" + good[0] + " > " + bad[0] + ")"
	case c.Op == delta.Replace:
		return place + " (changed)"
	}
	return place + " (" + presence(c) + ")"
}

func isBlock(value any) bool {
	switch value.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}
