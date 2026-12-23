//go:build e2e

package sandbox

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

const testCluster = "kubisect-e2e"

// box is shared by all tests here, because making a cluster takes half a minute.
var box *Sandbox

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	box, err = Open(ctx, Options{
		Name:      testCluster,
		NodeImage: os.Getenv("KUBISECT_NODE_IMAGE"),
		Keep:      os.Getenv("KUBISECT_KEEP") != "",
		Log:       func(line string) { fmt.Println("sandbox:", line) },
	})
	if err != nil {
		fmt.Println("open:", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := box.Close(); err != nil {
		fmt.Println("close:", err)
		code = 1
	}
	os.Exit(code)
}

func set(t *testing.T, text string) *manifest.Set {
	t.Helper()
	s, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	manifest.Align(s, s)
	return s
}

func apply(t *testing.T, text string) verdict.Applied {
	t.Helper()
	applied, err := box.Apply(t.Context(), set(t, text))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	t.Cleanup(func() {
		if err := box.Reset(context.Background()); err != nil {
			t.Errorf("Reset: %v", err)
		}
	})
	return applied
}

// finished waits for a pod to end and returns its phase and log.
func finished(t *testing.T, namespace, name string) (corev1.PodPhase, string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		pod, err := box.client.CoreV1().Pods(namespace).Get(t.Context(), name, metav1.GetOptions{})
		if err == nil && (pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed) {
			log, err := box.Log(t.Context(), verdict.Source{Namespace: namespace, Pod: name, Container: pod.Spec.Containers[0].Name})
			if err != nil {
				t.Fatal(err)
			}
			return pod.Status.Phase, log
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("pod %s did not finish", name)
	return "", ""
}

func shellPod(name, script string) string {
	return fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: shop}
spec:
  restartPolicy: Never
  containers:
  - name: sh
    image: busybox:1.36
    command: [sh, -c, %q]
`, name, script)
}

func TestClusterNotMadeByKubisectIsRefused(t *testing.T) {
	ctx := t.Context()
	configMaps := box.client.CoreV1().ConfigMaps("kube-system")
	saved, err := configMaps.Get(ctx, marker, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the sandbox has no marker: %v", err)
	}
	if err := configMaps.Delete(ctx, marker, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := box.checkMarker(ctx); err == nil || !strings.Contains(err.Error(), "did not create") {
		t.Errorf("err = %v, want a refusal", err)
	}
	if _, err := box.Apply(ctx, set(t, shellPod("never", "true"))); err == nil {
		t.Error("Apply wrote to a cluster without the marker")
	}
	saved.ResourceVersion = ""
	if _, err := configMaps.Create(ctx, saved, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Prod manifests come with prod credentials. They must not reach anything real from here.
func TestPodsReachTheClusterButNothingOutside(t *testing.T) {
	apply(t, shellPod("probe", `
nslookup kubernetes.default.svc.cluster.local >/dev/null 2>&1 && echo dns-ok
nc -w 5 kubernetes.default.svc.cluster.local 443 </dev/null && echo api-ok
nc -w 5 1.1.1.1 443 </dev/null && echo INTERNET-REACHED
nc -w 5 "$(ip route | awk '/default/ {print $3}')" 22 </dev/null
true`))
	phase, log := finished(t, "shop", "probe")
	if phase != corev1.PodSucceeded {
		t.Fatalf("probe ended as %s: %s", phase, log)
	}
	if !strings.Contains(log, "dns-ok") || !strings.Contains(log, "api-ok") {
		t.Errorf("in-cluster traffic is blocked too: %q", log)
	}
	if strings.Contains(log, "INTERNET-REACHED") {
		t.Error("the pod reached the internet")
	}
}

// The resolver in Alpine images tries "NAME.search.domain" first, and gives up on the name when
// that gets no proper answer. A cut-off name server must not look like a broken one.
func TestNamesAreAnsweredAtOnce(t *testing.T) {
	apply(t, "{apiVersion: v1, kind: Service, metadata: {name: api, namespace: shop}, spec: {ports: [{port: 80}]}}\n---"+strings.Replace(shellPod("names", `
import socket, time
for name in ["api", "api.shop.svc.cluster.local", "payments.example.com"]:
    began = time.time()
    try:
        answer = "found" if socket.gethostbyname(name) else ""
    except OSError as error:
        answer = "not found, %s" % error
    print(name, answer, "slow" if time.time() - began > 2 else "fast")
`), "image: busybox:1.36\n    command: [sh, -c,", "image: python:3.13-alpine\n    command: [python, -c,", 1))
	_, log := finished(t, "shop", "names")
	for _, want := range []string{"api found fast", "api.shop.svc.cluster.local found fast", "payments.example.com not found"} {
		if !strings.Contains(log, want) {
			t.Errorf("%q is missing in:\n%s", want, log)
		}
	}
	if strings.Contains(log, "slow") {
		t.Errorf("a name took long:\n%s", log)
	}
}

func TestApplyReportsWhatTheServerRefuses(t *testing.T) {
	applied := apply(t, `
{apiVersion: v1, kind: Service, metadata: {name: broken, namespace: shop}, spec: {ports: [{port: 99999}]}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: fine, namespace: shop}}
---
{apiVersion: autoscaling/v2beta2, kind: HorizontalPodAutoscaler, metadata: {name: old, namespace: shop}}
---
{apiVersion: monitoring.coreos.com/v1, kind: ServiceMonitor, metadata: {name: web, namespace: shop}}
`)
	if len(applied.Rejections) != 2 {
		t.Fatalf("rejections = %+v, want the service and the old API version", applied.Rejections)
	}
	byName := map[string]string{}
	for _, r := range applied.Rejections {
		byName[r.Object.Name] = r.Message
	}
	if !strings.Contains(byName["broken"], "99999") {
		t.Errorf("message for the service = %q", byName["broken"])
	}
	if !strings.Contains(byName["old"], "autoscaling/v2beta2") {
		t.Errorf("message for the autoscaler = %q", byName["old"])
	}
	if len(applied.Skipped) != 1 || applied.Skipped[0].Kind != "ServiceMonitor" {
		t.Errorf("skipped = %v, want the kind this cluster does not know", applied.Skipped)
	}
}

func TestApplyWarnsAboutMisspelledFields(t *testing.T) {
	applied := apply(t, `
apiVersion: v1
kind: Pod
metadata: {name: typo, namespace: shop}
spec:
  containers: [{name: sh, image: "busybox:1.36", command: [sleep, "60"], readinesProbe: {exec: {command: ["true"]}}}]
`)
	if len(applied.Warnings) != 1 || !strings.Contains(applied.Warnings[0], "readinesProbe") {
		t.Errorf("warnings = %v", applied.Warnings)
	}
}

func TestResetLeavesNothingBehind(t *testing.T) {
	ctx := t.Context()
	app := `
{apiVersion: v1, kind: Namespace, metadata: {name: shop, labels: {pod-security.kubernetes.io/enforce: baseline}}}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRole, metadata: {name: shop-reader}, rules: []}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: db, namespace: shop}
spec:
  serviceName: db
  selector: {matchLabels: {app: db}}
  template:
    metadata: {labels: {app: db}}
    spec: {containers: [{name: sh, image: "busybox:1.36", command: [sleep, "600"], volumeMounts: [{name: data, mountPath: /data}]}]}
  volumeClaimTemplates:
  - {metadata: {name: data}, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Mi}}}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  selector: {matchLabels: {app: web}}
  template: {metadata: {labels: {app: web}}, spec: {containers: [{name: sh, image: "busybox:1.36", command: [sleep, "600"]}]}}
`
	for round := range 2 { // the second round also shows that names can be used again at once
		applied, err := box.Apply(ctx, set(t, app))
		if err != nil || len(applied.Rejections) > 0 {
			t.Fatalf("round %d: %v %+v", round, err, applied.Rejections)
		}
		deadline := time.Now().Add(90 * time.Second)
		for {
			state, err := box.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			running := 0
			for _, pod := range state.Pods {
				if pod.Status.Phase == corev1.PodRunning {
					running++
				}
			}
			if running == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: %d pods running, want 2", round, running)
			}
			time.Sleep(200 * time.Millisecond)
		}

		start := time.Now()
		if err := box.Reset(ctx); err != nil {
			t.Fatal(err)
		}
		t.Logf("round %d: reset took %s", round, time.Since(start).Round(time.Millisecond))

		pods, _ := box.client.CoreV1().Pods("shop").List(ctx, metav1.ListOptions{})
		claims, _ := box.client.CoreV1().PersistentVolumeClaims("shop").List(ctx, metav1.ListOptions{})
		sets, _ := box.client.AppsV1().ReplicaSets("shop").List(ctx, metav1.ListOptions{})
		events, _ := box.client.CoreV1().Events("shop").List(ctx, metav1.ListOptions{})
		if n := len(pods.Items) + len(claims.Items) + len(sets.Items) + len(events.Items); n > 0 {
			t.Errorf("round %d: %d pods, %d claims, %d replica sets, %d events left", round, len(pods.Items), len(claims.Items), len(sets.Items), len(events.Items))
		}
		if _, err := box.client.RbacV1().ClusterRoles().Get(ctx, "shop-reader", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("round %d: the cluster role is still there: %v", round, err)
		}
		namespace, err := box.client.CoreV1().Namespaces().Get(ctx, "shop", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, still := namespace.Labels["pod-security.kubernetes.io/enforce"]; still {
			t.Errorf("round %d: the namespace kept its labels", round)
		}
	}
}
