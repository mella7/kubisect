package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/sandbox"
)

// progress shows what is going on, one line per experiment. On a terminal the line is there
// while the experiment runs.
type progress struct {
	out    io.Writer
	hide   *redact.Redactor
	colors bool
	width  int // of the terminal, or 0 when it is none
}

func newProgress(out io.Writer, hide *redact.Redactor) *progress {
	p := &progress{out: out, hide: hide, colors: wantsColors(out)}
	if file, ok := out.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		p.width, _, _ = term.GetSize(int(file.Fd()))
	}
	return p
}

// wantsColors tells whether the output is a terminal whose user has nothing against colors.
func wantsColors(out io.Writer) bool {
	file, ok := out.(*os.File)
	return ok && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(file.Fd()))
}

// say prints a message. On a terminal, the steps of starting the cluster give way to whatever
// comes next.
func (p *progress) say(text string) {
	text = p.hide.Text(text)
	p.clear()
	if p.width > 0 && strings.HasPrefix(text, sandbox.Starting) {
		fmt.Fprint(p.out, shorten(text, p.width-1))
		return
	}
	fmt.Fprintln(p.out, text)
}

// clear removes what a passing message left on the current line.
func (p *progress) clear() {
	if p.width > 0 {
		fmt.Fprint(p.out, "\r\x1b[K")
	}
}

func (p *progress) step(s engine.Step) {
	what := fmt.Sprintf("%3d  %s", s.Run, p.hide.Text(s.Describe()))
	const column = 74
	if p.width > 0 {
		what = shorten(what, min(p.width-20, column))
	}
	if !s.Done {
		if p.width > 0 {
			p.clear()
			fmt.Fprint(p.out, what+" ...")
		}
		return
	}
	outcome, color := string(s.Outcome), "31"
	switch s.Outcome {
	case engine.Works:
		color = "32"
	case engine.Fails:
		outcome = "breaks"
	case engine.Differs:
		outcome, color = "breaks in another way", "33"
	}
	if p.colors {
		outcome = "\x1b[" + color + "m" + outcome + "\x1b[0m"
	}
	p.clear()
	fmt.Fprintf(p.out, "%-*s  %5.1fs  %s\n", column, what, s.Took.Seconds(), outcome)
	if s.Phase == engine.PhaseBad && s.Failure != nil {
		fmt.Fprintf(p.out, "     %s\n", s.Failure.Title())
	}
}

func shorten(text string, width int) string {
	if runes := []rune(text); width > 3 && len(runes) > width {
		return strings.TrimSpace(string(runes[:width-3])) + "..."
	}
	return text
}
