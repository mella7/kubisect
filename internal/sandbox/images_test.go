package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/kind/pkg/cluster/nodes"
	"sigs.k8s.io/kind/pkg/exec"
)

// fakeNode has some images and remembers what is imported into it.
type fakeNode struct {
	nodes.Node
	has      []string
	imported []string
}

func (n *fakeNode) Command(name string, args ...string) exec.Cmd {
	return n.CommandContext(context.Background(), name, args...)
}

func (n *fakeNode) CommandContext(_ context.Context, name string, args ...string) exec.Cmd {
	return &fakeCommand{node: n, line: strings.Join(append([]string{name}, args...), " ")}
}

type fakeCommand struct {
	node   *fakeNode
	line   string
	stdin  io.Reader
	stdout io.Writer
}

func (c *fakeCommand) SetEnv(...string) exec.Cmd      { return c }
func (c *fakeCommand) SetStdin(r io.Reader) exec.Cmd  { c.stdin = r; return c }
func (c *fakeCommand) SetStdout(w io.Writer) exec.Cmd { c.stdout = w; return c }
func (c *fakeCommand) SetStderr(io.Writer) exec.Cmd   { return c }

func (c *fakeCommand) Run() error {
	switch {
	case strings.HasPrefix(c.line, "containerd config dump"):
		_, err := io.WriteString(c.stdout, "version = 3\n[plugins]\n[plugins.'io.containerd.cri.v1.images']\nsnapshotter = 'overlayfs'\n")
		return err
	case strings.HasPrefix(c.line, "crictl inspecti "):
		if !slices.Contains(c.node.has, strings.TrimPrefix(c.line, "crictl inspecti ")) {
			return errors.New("no such image")
		}
		_, err := io.WriteString(c.stdout, `{"status":{"id":"sha256:1"}}`)
		return err
	case strings.HasPrefix(c.line, "ctr "):
		var archive bytes.Buffer
		if _, err := archive.ReadFrom(c.stdin); err != nil {
			return err
		}
		if !strings.HasPrefix(archive.String(), "archive of ") {
			return errors.New("not an archive")
		}
		c.node.imported = append(c.node.imported, strings.TrimSpace(archive.String()))
		return nil
	}
	return errors.New("unexpected command " + c.line)
}

// fakeDocker puts a docker command in the path that knows two images. When it is old, it does
// not know --platform.
func fakeDocker(t *testing.T, old bool) string {
	t.Helper()
	flag := `[ "$2" = --platform ] && shift 2`
	if old {
		flag = `[ "$2" = --platform ] && { echo "unknown flag: --platform" >&2; exit 125; }`
	}
	script := `#!/bin/sh
case "$1" in
image) [ "$3" = shop:1 ] || [ "$3" = broken:1 ] ;;
save) ` + flag + `; [ "$2" = broken:1 ] && exit 1; echo "archive of $2" ;;
esac
`
	path := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Both can be installed, and "docker" can be another name for Podman.
func TestContainerToolIsTheOneThatKindWouldUse(t *testing.T) {
	install := func(t *testing.T, tools map[string]string) {
		folder := t.TempDir()
		for name, version := range tools {
			if err := os.WriteFile(filepath.Join(folder, name), []byte("#!/bin/sh\necho '"+version+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", folder)
	}
	docker, podman := "Docker version 29.10.1, build c48360f", "podman version 6.2.1"
	for name, test := range map[string]struct {
		tools       map[string]string
		wanted, got string
	}{
		"docker":            {map[string]string{"docker": docker, "podman": podman}, "", "docker"},
		"podman":            {map[string]string{"podman": podman}, "", "podman"},
		"podman as docker":  {map[string]string{"docker": podman, "podman": podman}, "", "podman"},
		"podman on request": {map[string]string{"docker": docker, "podman": podman}, "podman", "podman"},
		"nothing":           {nil, "", "docker"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KIND_EXPERIMENTAL_PROVIDER", test.wanted)
			install(t, test.tools)
			if got := containerTool(); got != test.got {
				t.Errorf("got %s, want %s", got, test.got)
			}
		})
	}
}

func TestLocalImagesAreCopied(t *testing.T) {
	for _, old := range []bool{false, true} {
		var said []string
		node := &fakeNode{has: []string{"nginx:1"}}
		s := &Sandbox{node: node, tool: fakeDocker(t, old), log: func(line string) { said = append(said, line) }}
		copied := s.LoadImages(t.Context(), []string{"nginx:1", "shop:1", "only-in-registry:1", "broken:1"})
		if !slices.Equal(copied, []string{"shop:1"}) || !slices.Equal(node.imported, []string{"archive of shop:1"}) {
			t.Errorf("old docker = %v: copied %q, imported %q", old, copied, node.imported)
		}
		if !strings.Contains(strings.Join(said, "\n"), "broken:1") {
			t.Errorf("nothing was said about the image that could not be copied: %q", said)
		}
	}
}

func TestStartFailuresAreExplained(t *testing.T) {
	for journal, want := range map[string]string{
		`kubelet[822]: E1222 run.go:72] "command failed" err="inotify_init: too many open files"`:                                                   "shop and lab",
		`containerd[110]: failed to create task: write /run/x: no space left on device`:                                                             "disk",
		`kubelet[822]: "command failed" err="failed to validate kubelet configuration: kubelet is configured to not run on a host using cgroup v1"`: "cgroup v1",
		`kernel: fork: cannot allocate memory`:         "memory",
		`kubelet[822]: I1222 server.go:1] all is well`: "",
	} {
		got := whyNotStarted(journal, []string{"shop", "lab"})
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s\nis explained as %q, want something about %q", journal, got, want)
		}
	}
	if got := whyNotStarted("too many open files", nil); strings.Contains(got, "kind cluster") || !strings.Contains(got, "sysctl") {
		t.Errorf("without other clusters: %q", got)
	}
}

func TestUnreachableDockerIsExplainedInOneLine(t *testing.T) {
	folder := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = -v ] && echo 'Docker version 1' && exit\necho 'failed to connect to the docker API at unix:///var/run/docker.sock' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(folder, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder+":/usr/bin:/bin")
	t.Setenv("KIND_EXPERIMENTAL_PROVIDER", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := Open(t.Context(), Options{})
	if want := "cannot use docker: failed to connect to the docker API at unix:///var/run/docker.sock"; err == nil || err.Error() != want {
		t.Errorf("got  %v\nwant %s", err, want)
	}
}

func TestFreeMemory(t *testing.T) {
	if free, known := freeMemory("MemTotal:        7511040 kB\nMemFree:          215040 kB\nMemAvailable:    1137664 kB\n"); !known || free != 1111 {
		t.Errorf("got %d MB, known = %v", free, known)
	}
	if _, known := freeMemory("something else"); known {
		t.Error("the memory of an unknown system is known")
	}
}
