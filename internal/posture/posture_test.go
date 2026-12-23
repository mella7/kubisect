package posture

import (
	"slices"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/manifest"
)

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func pod(spec string) string {
	return "{apiVersion: apps/v1, kind: Deployment, metadata: {name: web, namespace: shop}, spec: {template: {spec: {" + spec + "}}}}"
}

const hardened = `containers: [{name: web, image: web:1, resources: {limits: {memory: 64Mi}}, securityContext: {readOnlyRootFilesystem: true, runAsNonRoot: true, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}, seccompProfile: {type: RuntimeDefault}}}]`

func TestLosingAProtectionIsWeaker(t *testing.T) {
	before := parse(t, pod(hardened))
	for change, want := range map[[2]string]string{
		{"readOnlyRootFilesystem: true, ", ""}:                                    "Deployment/web: container web can write to its whole filesystem",
		{"runAsNonRoot: true, ", ""}:                                              "Deployment/web: container web may run as root",
		{"allowPrivilegeEscalation: false, ", ""}:                                 "Deployment/web: container web may gain privileges",
		{"drop: [ALL]", "drop: []"}:                                               "Deployment/web: container web keeps its default capabilities",
		{", seccompProfile: {type: RuntimeDefault}", ""}:                          "Deployment/web: container web runs without a seccomp profile",
		{"resources: {limits: {memory: 64Mi}}, ", ""}:                             "Deployment/web: container web has no memory limit",
		{"drop: [ALL]", "drop: [ALL], add: [NET_BIND_SERVICE]"}:                   "Deployment/web: container web gets the capability NET_BIND_SERVICE",
		{"containers:", "hostNetwork: true, containers:"}:                         "Deployment/web: pods use hostNetwork",
		{"containers:", "volumes: [{name: h, hostPath: {path: /}}], containers:"}: "Deployment/web: pods mount / from the node",
	} {
		text := strings.Replace(pod(hardened), change[0], change[1], 1)
		if text == pod(hardened) {
			t.Fatalf("fixture: %q not found", change[0])
		}
		if got := Weaker(before, parse(t, text)); !slices.Equal(got, []string{want}) {
			t.Errorf("%q -> %q: weaker = %q, want %q", change[0], change[1], got, want)
		}
	}
}

func TestEqualOrStrongerIsNotWeaker(t *testing.T) {
	before := parse(t, pod(`containers: [{name: web}]`))
	if got := Weaker(before, parse(t, pod(hardened))); len(got) > 0 {
		t.Errorf("weaker = %q", got)
	}
	if got := Weaker(before, before); len(got) > 0 {
		t.Errorf("weaker = %q", got)
	}
}

// A user ID other than 0 protects as well as runAsNonRoot, on the pod as well as on the
// container.
func TestPodSettingsCount(t *testing.T) {
	before := parse(t, pod(`securityContext: {runAsNonRoot: true}, containers: [{name: web}]`))
	if got := Weaker(before, parse(t, pod(`securityContext: {runAsUser: 1000}, containers: [{name: web}]`))); len(got) > 0 {
		t.Errorf("weaker = %q", got)
	}
	if got := Weaker(before, parse(t, pod(`securityContext: {runAsNonRoot: true}, containers: [{name: web, securityContext: {runAsNonRoot: false}}]`))); len(got) != 1 {
		t.Errorf("weaker = %q, want the container to override the pod", got)
	}
}

const role = `
{apiVersion: rbac.authorization.k8s.io/v1, kind: Role, metadata: {name: web, namespace: shop}, rules: [{apiGroups: [""], resources: [pods], verbs: [get]}]}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: web, namespace: shop}, roleRef: {kind: Role, name: web}, subjects: [{kind: ServiceAccount, name: web, namespace: shop}]}
`

func TestMorePermissionsAreWeaker(t *testing.T) {
	before := parse(t, role)
	after := parse(t, strings.Replace(role, "verbs: [get]", "verbs: [get, list]", 1))
	if got := Weaker(before, after); !slices.Equal(got, []string{"Role/web: may also list pods"}) {
		t.Errorf("weaker = %q", got)
	}
	if got := Weaker(after, before); len(got) > 0 {
		t.Errorf("fewer permissions are called weaker: %q", got)
	}
}

func TestOpenerNetworkAndNamespaceAreWeaker(t *testing.T) {
	before := parse(t, `
{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny}}
---
{apiVersion: v1, kind: Namespace, metadata: {name: shop, labels: {pod-security.kubernetes.io/enforce: restricted}}}
`)
	after := parse(t, "{apiVersion: v1, kind: Namespace, metadata: {name: shop, labels: {pod-security.kubernetes.io/enforce: baseline}}}")
	want := []string{"NetworkPolicy/deny is gone", "Namespace/shop: pod security goes from restricted to baseline"}
	if got := Weaker(before, after); !slices.Equal(got, want) {
		t.Errorf("weaker = %q, want %q", got, want)
	}
}

func TestSomeFixesAreNeverAllowed(t *testing.T) {
	before := parse(t, pod(hardened)+"\n---\n"+role)
	for name, text := range map[string]string{
		"privileged":    strings.Replace(pod(hardened), "readOnlyRootFilesystem: true", "privileged: true", 1),
		"host path":     strings.Replace(pod(hardened), "containers:", "volumes: [{name: h, hostPath: {path: /}}], containers:", 1),
		"host network":  strings.Replace(pod(hardened), "containers:", "hostNetwork: true, containers:", 1),
		"SYS_ADMIN":     strings.Replace(pod(hardened), "drop: [ALL]", "drop: [ALL], add: [SYS_ADMIN]", 1),
		"unconfined":    strings.Replace(pod(hardened), "RuntimeDefault", "Unconfined", 1),
		"all verbs":     strings.Replace(role, "verbs: [get]", `verbs: ["*"]`, 1),
		"all resources": strings.Replace(role, "resources: [pods]", `resources: ["*"]`, 1),
		"cluster admin": "{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRoleBinding, metadata: {name: x}, roleRef: {kind: ClusterRole, name: cluster-admin}}",
	} {
		if err := Allowed(before, parse(t, text)); err == nil {
			t.Errorf("%s is allowed", name)
		}
		if err := Allowed(parse(t, text), parse(t, text)); err != nil {
			t.Errorf("%s is refused although it was there before: %v", name, err)
		}
	}
	if err := Allowed(before, before); err != nil {
		t.Error(err)
	}
	fine := strings.Replace(pod(hardened), "drop: [ALL]", "drop: [ALL], add: [NET_BIND_SERVICE]", 1)
	if err := Allowed(before, parse(t, fine)); err != nil {
		t.Errorf("NET_BIND_SERVICE is refused: %v", err)
	}
}
