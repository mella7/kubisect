package lines

import (
	"strings"
	"testing"
)

func TestUnifiedShowsOnlyWhatChangedWithSomeContext(t *testing.T) {
	before := "a\nb\nc\nd\ne\nf\ng\nh\n"
	after := "a\nb\nc\nd\nE\nf\ng\nh\ni\n"
	got := Unified("Deployment/web", before, after, 1)
	want := `--- Deployment/web
+++ Deployment/web
@@ -4,3 +4,3 @@
 d
-e
+E
 f
@@ -8,1 +8,2 @@
 h
+i
`
	if got != want {
		t.Errorf("diff:\n%s\nwant:\n%s", got, want)
	}
}

func TestCloseChangesShareOneHunk(t *testing.T) {
	got := Unified("x", "a\nb\nc\nd\n", "A\nb\nc\nD\n", 1)
	if strings.Count(got, "@@ -") != 1 {
		t.Errorf("diff:\n%s\nwant one hunk", got)
	}
	want := "@@ -1,4 +1,4 @@\n-a\n+A\n b\n c\n-d\n+D\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("diff:\n%s\nwant it to end with:\n%s", got, want)
	}
}

func TestNewAndRemovedFiles(t *testing.T) {
	if got, want := Unified("x", "", "a\n", 3), "--- /dev/null\n+++ x\n@@ -0,0 +1,1 @@\n+a\n"; got != want {
		t.Errorf("new file:\n%s", got)
	}
	if got, want := Unified("x", "a\n", "", 3), "--- x\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-a\n"; got != want {
		t.Errorf("removed file:\n%s", got)
	}
}

func TestEqualTextsHaveNoDiff(t *testing.T) {
	if got := Unified("x", "a\n", "a\n", 3); got != "" {
		t.Errorf("diff = %q", got)
	}
	if n := Changed("a\nb\n", "a\nc\nd\n"); n != 3 {
		t.Errorf("changed lines = %d, want 3", n)
	}
}
