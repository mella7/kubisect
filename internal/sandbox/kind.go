package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode"

	"sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/log"
)

// containerTool returns the command that runs containers on this machine. Like the kind
// command, and unlike its library, it lets the user choose.
func containerTool() string {
	if name := os.Getenv("KIND_EXPERIMENTAL_PROVIDER"); name != "" {
		return name
	}
	for _, name := range []string{"docker", "nerdctl", "podman"} {
		// Podman can be installed under the name of Docker, so the name alone says nothing.
		version, err := exec.Command(name, "-v").Output()
		if err == nil && strings.HasPrefix(strings.ToLower(string(version)), name+" version") {
			return name
		}
	}
	return "docker"
}

func newProvider(tool string, progress func(string)) *cluster.Provider {
	runtime := cluster.ProviderWithDocker()
	switch tool {
	case "podman":
		runtime = cluster.ProviderWithPodman()
	case "nerdctl", "finch":
		runtime = cluster.ProviderWithNerdctl(tool)
	}
	return cluster.NewProvider(cluster.ProviderWithLogger(kindLogger{progress}), runtime)
}

// kindLogger passes on the steps kind reports while it makes a cluster.
type kindLogger struct{ progress func(string) }

func (l kindLogger) Warn(message string)               { l.Info(message) }
func (l kindLogger) Warnf(format string, args ...any)  { l.Infof(format, args...) }
func (l kindLogger) Error(message string)              { l.Info(message) }
func (l kindLogger) Errorf(format string, args ...any) { l.Infof(format, args...) }

func (l kindLogger) V(level log.Level) log.InfoLogger {
	if level > 0 || l.progress == nil {
		return log.NoopInfoLogger{}
	}
	return l
}

func (l kindLogger) Enabled() bool                    { return l.progress != nil }
func (l kindLogger) Infof(format string, args ...any) { l.Info(fmt.Sprintf(format, args...)) }

// Info keeps the start of each step, " • Preparing nodes 📦  ...", and drops the rest.
func (l kindLogger) Info(message string) {
	step, isStep := strings.CutPrefix(strings.TrimSpace(message), "•")
	if !isStep || l.progress == nil {
		return
	}
	plain := strings.Map(func(r rune) rune {
		if r > unicode.MaxLatin1 && r != '≤' {
			return -1
		}
		return r
	}, strings.TrimSuffix(strings.TrimSpace(step), "..."))
	l.progress(Starting + strings.ToLower(strings.TrimSpace(plain)))
}
