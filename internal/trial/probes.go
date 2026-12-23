package trial

import (
	"time"

	"github.com/mella7/kubisect/internal/manifest"
)

// headStart is how long the probes of a config may keep a healthy app from being ready.
func headStart(config *manifest.Set) time.Duration {
	return longest(config, func(container map[string]any) time.Duration {
		wait := allowance(manifest.Map(container, "startupProbe"))
		if ready := manifest.Map(container, "readinessProbe"); ready != nil {
			wait += seconds(ready, "initialDelaySeconds", 0) + seconds(ready, "periodSeconds", 10)
		}
		return wait
	})
}

// StrikeTime is how long the probes of a config need to notice that something is wrong, and
// to have the container killed for it.
func StrikeTime(config *manifest.Set) time.Duration {
	return longest(config, func(container map[string]any) time.Duration {
		liveness := manifest.Map(container, "livenessProbe")
		wait := allowance(manifest.Map(container, "startupProbe")) + allowance(liveness)
		if liveness != nil {
			wait += seconds(liveness, "timeoutSeconds", 1)
		}
		return wait
	})
}

// allowance is how long a probe may fail before that has consequences.
func allowance(probe map[string]any) time.Duration {
	if probe == nil {
		return 0
	}
	tries := seconds(probe, "failureThreshold", 3) / time.Second
	return seconds(probe, "initialDelaySeconds", 0) + tries*seconds(probe, "periodSeconds", 10)
}

func seconds(probe map[string]any, field string, otherwise float64) time.Duration {
	switch n := probe[field].(type) {
	case int64:
		otherwise = float64(n)
	case float64:
		otherwise = n
	}
	return time.Duration(otherwise * float64(time.Second))
}

func longest(config *manifest.Set, of func(container map[string]any) time.Duration) time.Duration {
	var most time.Duration
	for _, o := range config.Objects {
		for _, container := range manifest.Containers(o.PodSpec()) {
			most = max(most, of(container))
		}
	}
	return most
}
