// Package lab puts the parts together: the configs, the sandbox and the search.
package lab

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/sandbox"
	"github.com/mella7/kubisect/internal/trial"
)

// Box is a sandbox, or something that pretends to be one.
type Box interface {
	trial.Cluster
	Knows(key manifest.Key) bool
	LoadImages(ctx context.Context, images []string) (copied []string)
	Kubeconfig() string
	Close() error
}

// Options are what the user can choose.
type Options struct {
	Sandbox sandbox.Options
	Engine  engine.Options
	// Check is a shell command that must succeed once the app is up.
	Check string
}

// Lab is a sandbox that is ready for experiments.
type Lab struct {
	box     Box
	options Options
}

// Open starts the sandbox.
func Open(ctx context.Context, options Options) (*Lab, error) {
	options.Sandbox.AllowEgress = options.Engine.AllowEgress
	box, err := sandbox.Open(ctx, options.Sandbox)
	if err != nil {
		return nil, err
	}
	return New(box, options), nil
}

// New uses a sandbox that is there already.
func New(box Box, options Options) *Lab { return &Lab{box: box, options: options} }

// Close removes the sandbox, unless it should be kept.
func (l *Lab) Close() error { return l.box.Close() }

// Start prepares the search for what is wrong with the bad config.
func (l *Lab) Start(ctx context.Context, good, bad *manifest.Set, onStep func(engine.Step)) *engine.Session {
	e := &engine.Engine{
		Runner:  &trial.Runner{Cluster: l.box, Check: l.options.Check, Env: []string{"KUBECONFIG=" + l.box.Kubeconfig()}},
		Knows:   l.box.Knows,
		Options: l.options.Engine,
		OnStep:  onStep,
	}
	session := e.Start(good, bad)
	if copied := l.box.LoadImages(ctx, images(good, bad)); len(copied) > 0 {
		session.Note("images taken from this machine, not from a registry: " + strings.Join(copied, ", "))
	}
	return session
}

func images(configs ...*manifest.Set) []string {
	var all []string
	for _, config := range configs {
		for _, o := range config.Objects {
			for _, container := range manifest.Containers(o.PodSpec()) {
				all = append(all, manifest.Text(container, "image"))
			}
		}
	}
	slices.Sort(all)
	return slices.DeleteFunc(slices.Compact(all), func(image string) bool { return image == "" })
}

// Load reads both configs. What is in the shared files is added to both of them, except for
// objects they have themselves.
func Load(good, bad string, shared []string, stdin io.Reader) (goodSet, badSet *manifest.Set, err error) {
	if good == "-" && bad == "-" {
		return nil, nil, errors.New("only one of the configs can come from standard input")
	}
	extra := &manifest.Set{}
	if len(shared) > 0 {
		if extra, err = manifest.Load(shared, stdin); err != nil {
			return nil, nil, err
		}
	}
	read := func(name, path string) (*manifest.Set, error) {
		set, err := manifest.Load([]string{path}, stdin)
		if err == nil && len(set.Objects) == 0 {
			err = errors.New("there are no Kubernetes objects in " + path)
		}
		if err != nil {
			return nil, fmt.Errorf("%s config: %w", name, err)
		}
		for _, o := range extra.Clone().Objects {
			if _, there := set.Get(o.Key); !there {
				set.Put(o)
			}
		}
		manifest.Clean(set)
		return set, nil
	}
	goodSet, goodErr := read("good", good)
	badSet, badErr := read("bad", bad)
	return goodSet, badSet, cmp.Or(goodErr, badErr)
}
