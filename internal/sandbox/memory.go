package sandbox

import (
	"fmt"
	"os"
	"strings"
)

// needed is what a kind cluster with one node takes, in megabytes.
const needed = 1000

// warnAboutMemory says so when the sandbox will push this machine into swapping. Everything
// still works then, but not at a speed that anybody likes.
func (s *Sandbox) warnAboutMemory() {
	text, _ := os.ReadFile("/proc/meminfo") // only there on Linux
	if free, known := freeMemory(string(text)); known && free < needed+200 {
		s.log(fmt.Sprintf("only %d MB of memory are free and the test cluster needs about %d, this will be slow", free, needed))
	}
}

func freeMemory(meminfo string) (megabytes int, known bool) {
	_, after, found := strings.Cut(meminfo, "MemAvailable:")
	if !found {
		return 0, false
	}
	var kilobytes int
	_, err := fmt.Sscan(after, &kilobytes)
	return kilobytes / 1024, err == nil
}
