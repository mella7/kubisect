package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"

	"sigs.k8s.io/kind/pkg/cluster/nodeutils"
)

// LoadImages copies the images that this machine has into the sandbox, which also makes
// private and unpublished ones available. The sandbox pulls the others itself.
func (s *Sandbox) LoadImages(ctx context.Context, images []string) (copied []string) {
	for _, image := range images {
		if _, err := nodeutils.ImageID(s.node, image); err == nil {
			continue
		}
		if err := exec.CommandContext(ctx, s.tool, "image", "inspect", image).Run(); err != nil {
			continue
		}
		s.log("copying the image " + image + " from this machine")
		// Docker may list all platforms of an image and have only one of them, which cannot be
		// imported. Old versions do not know the flag, and do not have the problem.
		err := s.copyImage(ctx, "save", "--platform", "linux/"+runtime.GOARCH, image)
		if err != nil {
			err = s.copyImage(ctx, "save", image)
		}
		if err != nil {
			s.log(fmt.Sprintf("could not copy %s, it will be pulled: %v", image, err))
			continue
		}
		copied = append(copied, image)
	}
	return copied
}

func (s *Sandbox) copyImage(ctx context.Context, args ...string) error {
	save := exec.CommandContext(ctx, s.tool, args...)
	var complaint bytes.Buffer
	save.Stderr = &complaint
	archive, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	if err := save.Start(); err != nil {
		return err
	}
	loadErr := nodeutils.LoadImageArchive(s.node, archive)
	_, _ = io.Copy(io.Discard, archive) // lets the command end when the import did not read it all
	if err := save.Wait(); err != nil {
		return errors.New(strings.TrimSpace(complaint.String() + " " + err.Error()))
	}
	return loadErr
}

// whyNotStarted looks for a known problem in the log of a cluster that did not come up.
// others are the kind clusters that run at the same time.
func whyNotStarted(journal string, others []string) string {
	switch {
	case strings.Contains(journal, "too many open files"):
		problem, way := "this machine has no inotify instances left", "Allow more"
		if len(others) > 0 {
			what := "the kind cluster " + others[0] + " uses"
			if len(others) > 1 {
				what = "the kind clusters " + strings.Join(others[:len(others)-1], ", ") + " and " + others[len(others)-1] + " use"
			}
			problem += ", " + what + " them up"
			way = "Stop one of them, or allow more"
			if len(others) == 1 {
				way = "Stop it, or allow more"
			}
		}
		return problem + ". " + way + ": sudo sysctl fs.inotify.max_user_instances=512"
	case strings.Contains(journal, "no space left on device"):
		return "the disk is full"
	case strings.Contains(journal, "cannot allocate memory"):
		return "there is not enough free memory, the test cluster needs about 1 GB"
	case strings.Contains(journal, "cgroup v1"):
		return "this version of Kubernetes does not run on a machine with cgroup v1. Pick an older one, for example --node-image kindest/node:v1.34.0"
	}
	return ""
}
