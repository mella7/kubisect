package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mella7/kubisect/internal/clustertest"
	"github.com/mella7/kubisect/internal/lab"
	"github.com/mella7/kubisect/internal/manifest"
)

func config(t *testing.T, name, container string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	text := `
{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {template: {spec: {containers: [{name: web, image: shop:1, ` + container + `}]}}}}
---
{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny}}
---
{apiVersion: v1, kind: Secret, metadata: {name: db}, stringData: {password: correct-horse}}
`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// needsTmp crashes when its filesystem is read-only and /tmp is not mounted.
func needsTmp(set *manifest.Set) string {
	for _, o := range set.Objects {
		for _, container := range manifest.Containers(o.PodSpec()) {
			if manifest.At(container, "securityContext", "readOnlyRootFilesystem") == true && len(manifest.Maps(container, "volumeMounts")) == 0 {
				return "logged in with correct-horse\nOSError: Read-only file system: '/tmp/x'"
			}
		}
	}
	return ""
}

type fixture struct {
	client   *mcp.ClientSession
	opened   int
	broken   bool
	box      *clustertest.Cluster
	progress atomic.Int32
}

func connect(t *testing.T, crash func(*manifest.Set) string) *fixture {
	t.Helper()
	f := &fixture{}
	server := New("test", lab.Options{}, nil)
	server.open = func(_ context.Context, options lab.Options) (*lab.Lab, error) {
		f.opened++
		f.box = &clustertest.Cluster{Crash: crash}
		if f.broken {
			f.box.Err = errors.New("the sandbox does not answer")
		}
		return lab.New(f.box, options), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	serverSide, clientSide := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx, serverSide) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) { f.progress.Add(1) },
	})
	session, err := client.Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.client = session
	t.Cleanup(func() {
		session.Close()
		cancel()
		<-done
		if f.box != nil && !f.box.Closed {
			t.Error("the sandbox was left open")
		}
	})
	return f
}

func (f *fixture) call(t *testing.T, tool string, args map[string]any) (text string, failed bool) {
	t.Helper()
	params := &mcp.CallToolParams{Name: tool, Arguments: args}
	params.SetProgressToken("p")
	result, err := f.client.CallTool(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range result.Content {
		text += content.(*mcp.TextContent).Text
	}
	if strings.Contains(text, "correct-horse") {
		t.Errorf("a password got out:\n%s", text)
	}
	return text, result.IsError
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q is missing in:\n%s", part, text)
		}
	}
}

func TestToolsAreDescribed(t *testing.T) { synctest.Test(t, testToolsAreDescribed) }

func testToolsAreDescribed(t *testing.T) {
	f := connect(t, nil)
	list, err := f.client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" || tool.Annotations == nil {
			t.Errorf("%s has no description or annotations", tool.Name)
		}
	}
	if strings.Join(names, " ") != "compare_configs find_cause test_fix" {
		t.Errorf("tools = %v", names)
	}
}

func TestCompareNeedsNoCluster(t *testing.T) { synctest.Test(t, testCompareNeedsNoCluster) }

func testCompareNeedsNoCluster(t *testing.T) {
	f := connect(t, nil)
	text, failed := f.call(t, "compare_configs", map[string]any{"good": config(t, "good.yaml", "tty: false"), "bad": config(t, "bad.yaml", "tty: true")})
	if failed || f.opened != 0 {
		t.Errorf("failed = %v, clusters = %d", failed, f.opened)
	}
	contains(t, text, "Deployment/web containers[web].tty (false > true)", "1 difference")
}

func TestFindThenTestFix(t *testing.T) { synctest.Test(t, testFindThenTestFix) }

func testFindThenTestFix(t *testing.T) {
	f := connect(t, needsTmp)
	files := map[string]any{"good": config(t, "good.yaml", "tty: true"), "bad": config(t, "bad.yaml", "tty: true, securityContext: {readOnlyRootFilesystem: true}")}
	text, failed := f.call(t, "find_cause", files)
	if failed {
		t.Fatal(text)
	}
	contains(t, text, "CAUSE", "readOnlyRootFilesystem", "Read-only file system: '/tmp/x'", "PROOF")
	if f.progress.Load() == 0 {
		t.Error("no progress was reported")
	}
	runs := len(f.box.Applied)

	files["title"] = "mount an empty /tmp"
	files["objects"] = `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {template: {spec: {
containers: [{name: web, image: shop:1, tty: true, securityContext: {readOnlyRootFilesystem: true}, volumeMounts: [{name: tmp, mountPath: /tmp}]}],
volumes: [{name: tmp, emptyDir: {}}]}}}}`
	text, failed = f.call(t, "test_fix", files)
	if failed {
		t.Fatal(text)
	}
	contains(t, text, "works", "mount an empty /tmp", "+          name: tmp")
	if strings.Contains(text, "less secure") {
		t.Errorf("a harmless fix is called less secure:\n%s", text)
	}
	if got := len(f.box.Applied) - runs; got != 1 || f.opened != 1 {
		t.Errorf("%d experiments and %d clusters, want one more experiment in the same cluster", got, f.opened)
	}

	files["title"], files["objects"] = "drop the policy", ""
	files["remove"] = []string{"NetworkPolicy/deny"}
	text, _ = f.call(t, "test_fix", files)
	contains(t, text, "fails", "Read-only file system: '/tmp/x'", "less secure: NetworkPolicy/deny is gone")

	files["objects"], files["remove"] = "", []string{"Service/none"}
	if text, failed = f.call(t, "test_fix", files); !failed || !strings.Contains(text, "Service/none") {
		t.Errorf("removing what is not there: %q", text)
	}
	delete(files, "remove")
	if text, failed = f.call(t, "test_fix", files); !failed || !strings.Contains(text, "nothing") {
		t.Errorf("an empty fix: %q", text)
	}
}

func TestDangerousFixIsRefused(t *testing.T) { synctest.Test(t, testDangerousFixIsRefused) }

func testDangerousFixIsRefused(t *testing.T) {
	f := connect(t, needsTmp)
	text, _ := f.call(t, "test_fix", map[string]any{
		"good": config(t, "good.yaml", "tty: true"), "bad": config(t, "bad.yaml", "tty: true, securityContext: {readOnlyRootFilesystem: true}"),
		"title":   "just make it privileged",
		"objects": "{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {template: {spec: {containers: [{name: web, image: shop:1, securityContext: {privileged: true}}]}}}}",
	})
	contains(t, text, "refused", "is privileged")
	for _, applied := range f.box.Applied {
		for _, o := range applied.Objects {
			for _, container := range manifest.Containers(o.PodSpec()) {
				if manifest.At(container, "securityContext", "privileged") == true {
					t.Error("the privileged container was run")
				}
			}
		}
	}
}

// Docker may restart while the agent is still there.
func TestBrokenSandboxIsReplaced(t *testing.T) { synctest.Test(t, testBrokenSandboxIsReplaced) }

func testBrokenSandboxIsReplaced(t *testing.T) {
	f := connect(t, needsTmp)
	files := map[string]any{"good": config(t, "good.yaml", "tty: true"), "bad": config(t, "bad.yaml", "tty: true, securityContext: {readOnlyRootFilesystem: true}")}
	f.broken = true
	if text, failed := f.call(t, "find_cause", files); !failed || !strings.Contains(text, "does not answer") {
		t.Errorf("failed = %v, %q", failed, text)
	}
	f.broken = false
	if text, failed := f.call(t, "find_cause", files); failed || f.opened != 2 {
		t.Errorf("failed = %v after %d clusters, %q", failed, f.opened, text)
	}

	works := map[string]any{"good": files["good"], "bad": config(t, "other.yaml", "tty: false"), "title": "x", "remove": []string{"NetworkPolicy/deny"}}
	if text, failed := f.call(t, "test_fix", works); !failed || !strings.Contains(text, "nothing to fix") || f.opened != 2 {
		t.Errorf("failed = %v after %d clusters, %q", failed, f.opened, text)
	}
}

func TestMistakesComeBackAsText(t *testing.T) { synctest.Test(t, testMistakesComeBackAsText) }

func testMistakesComeBackAsText(t *testing.T) {
	f := connect(t, needsTmp)
	text, failed := f.call(t, "find_cause", map[string]any{"good": "/no/such.yaml", "bad": "/no/such.yaml"})
	if !failed || !strings.Contains(text, "good config") || f.opened != 0 {
		t.Errorf("failed = %v, %q", failed, text)
	}
}
