package cli

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/sandbox"
)

// onScreen returns what a terminal shows in the end.
func onScreen(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if at := strings.LastIndex(line, "\r\x1b[K"); at >= 0 {
			lines[i] = line[at+len("\r\x1b[K"):]
		}
	}
	return strings.Join(lines, "\n")
}

// On a terminal, things that are only interesting while they last share one line.
func TestPassingMessagesLeaveNoTrace(t *testing.T) {
	step := engine.Step{Run: 1, Phase: engine.PhaseGood}
	done := step
	done.Done, done.Outcome, done.Took = true, engine.Works, 2*time.Second
	result := fmt.Sprintf("%-74s    2.0s  works\n", "  1  the good config")
	for width, want := range map[int]string{
		0:   "creating\n" + sandbox.Starting + "a\n" + sandbox.Starting + "b\n1 difference\n" + result,
		120: "creating\n1 difference\n" + result,
	} {
		var out bytes.Buffer
		p := &progress{out: &out, hide: redact.New(), width: width}
		for _, line := range []string{"creating", sandbox.Starting + "a", sandbox.Starting + "b", "1 difference"} {
			p.say(line)
		}
		p.step(step)
		p.step(done)
		if got := onScreen(out.String()); got != want {
			t.Errorf("width %d:\n%q\nwant\n%q", width, got, want)
		}
	}
}
