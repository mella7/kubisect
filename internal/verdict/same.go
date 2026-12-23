package verdict

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Same tells whether two failures are the same problem. It is what keeps the search on track:
// a config with only some of the changes often breaks too, but for a reason of its own.
//
// Kubernetes' messages have to match almost word for word. Logs are compared by the lines
// that look like errors, without time stamps, addresses and other things that differ each time.
func Same(a, b Failure) bool {
	if a.Class != b.Class || a.Workload != b.Workload || a.Container != b.Container || a.ExitCode != b.ExitCode {
		return false
	}
	switch a.Class {
	case OutOfMemory, Check, Stuck:
		return true
	case Crash:
		return sameLog(a.Log, b.Log)
	}
	return alike(a.Message, b.Message) >= 0.8
}

func sameLog(a, b []string) bool {
	x, y := Telling(a), Telling(b)
	if len(x) == 0 || len(y) == 0 {
		return len(x) == len(y)
	}
	// The last error is the one that ended the program.
	if alike(x[len(x)-1], y[len(y)-1]) < 0.5 {
		return false
	}
	// One log may have more to say. An app that waits for its database complains until it is
	// there, and that takes longer at one time than at another.
	if len(x) > len(y) {
		x, y = y, x
	}
	return float64(found(x, y)) >= 0.5*float64(len(x))
}

// found counts the lines that have a counterpart in the other log.
func found(lines, others []string) int {
	n := 0
	for _, line := range lines {
		if slices.ContainsFunc(others, func(other string) bool { return alike(line, other) >= 0.6 }) {
			n++
		}
	}
	return n
}

var (
	colors    = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")
	errorLike = regexp.MustCompile(`(?i)error|exception|fail|fatal|emerg|panic|denied|cannot|can't|could not|couldn't|unable|refused|not found|no such|not permitted|invalid|missing|unknown|forbidden|unauthorized|read-only|not set|required|timed? ?out|killed`)
	// headers come with every error of a kind and say nothing about which one it is.
	headers = regexp.MustCompile(`(?i)^\s*(traceback \(|npm (err!|error)|goroutine \d+|at \S+ ?\(|caused by:?\s*$)`)
	digits  = regexp.MustCompile(`\d+`)
)

// Telling returns the lines of a log that say what went wrong, at most six. When no line
// looks like an error, it returns the last two.
func Telling(log []string) []string {
	if errors := Errors(log); len(errors) > 0 {
		return errors
	}
	all := withoutBlanks(log)
	return all[max(0, len(all)-2):]
}

// Errors returns the last lines of a log that look like errors, at most six. What an app wrote
// again and again is only in there once.
func Errors(log []string) []string {
	var errors []string
	for _, line := range slices.Backward(withoutBlanks(log)) {
		known := slices.ContainsFunc(errors, func(other string) bool { return alike(line, other) >= 0.9 })
		if len(errors) < 6 && !known && errorLike.MatchString(line) && !headers.MatchString(line) {
			errors = append(errors, line)
		}
	}
	slices.Reverse(errors)
	return errors
}

func withoutBlanks(log []string) []string {
	var lines []string
	for _, line := range log {
		if line = strings.TrimSpace(colors.ReplaceAllString(line, "")); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// alike returns how many of the words in two texts are shared, from 0 to 1.
func alike(a, b string) float64 {
	x, y := words(a), words(b)
	if len(x) == 0 && len(y) == 0 {
		return 1
	}
	shared := 0
	for word := range x {
		if y[word] {
			shared++
		}
	}
	return float64(shared) / float64(len(x)+len(y)-shared)
}

// words cuts a text into words and drops what changes from run to run. Numbers inside paths
// and addresses are blurred, words that are part number, like pod names, are left out.
func words(text string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`,;(){}[]<>|", r)
	}) {
		word = strings.Trim(word, ".:=!?-")
		if digits.MatchString(word) {
			if !strings.ContainsAny(word, "/.:=") {
				continue
			}
			word = digits.ReplaceAllString(word, "#")
			if strings.Trim(word, "#.:/-tz") == "" {
				continue // a time, a date, an address
			}
		}
		if word != "" {
			set[word] = true
		}
	}
	return set
}
