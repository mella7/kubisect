package sandbox

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mella7/kubisect/internal/manifest"
)

// The one rule that must never break: kubisect creates and deletes things, so it only talks
// to a cluster on this machine.
func TestOnlyLocalClustersAreAccepted(t *testing.T) {
	for host, allowed := range map[string]bool{
		"https://127.0.0.1:40123":                        true,
		"https://[::1]:6443":                             true,
		"https://localhost:6443":                         true,
		"https://ABC.gr7.eu-central-1.eks.amazonaws.com": false,
		"https://10.0.0.5:6443":                          false,
		"https://127.0.0.1.evil.example.com":             false,
		"https://kubernetes.docker.internal:6443":        false,
		"": false,
		"https://user:secret@prod.example.com:443/127.0.0.1:80": false,
	} {
		if err := guardHost(host); (err == nil) != allowed {
			t.Errorf("%q: err = %v, want allowed = %v", host, err, allowed)
		}
	}
}

func TestObjectsAreCreatedBeforeWhatNeedsThem(t *testing.T) {
	set, err := manifest.Parse(strings.NewReader(`
{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}}
---
{apiVersion: example.com/v1, kind: Shop, metadata: {name: shop}}
---
{apiVersion: v1, kind: Service, metadata: {name: web}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: b}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: a}}
---
{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny}}
---
{apiVersion: v1, kind: ServiceAccount, metadata: {name: web}}
---
{apiVersion: apiextensions.k8s.io/v1, kind: CustomResourceDefinition, metadata: {name: shops.example.com}}
---
{apiVersion: v1, kind: Namespace, metadata: {name: shop}}
`), "test")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, o := range inOrder(set.Objects) {
		order = append(order, o.Key.String())
	}
	want := []string{
		"Namespace/shop", "CustomResourceDefinition/shops.example.com", "NetworkPolicy/deny",
		"ServiceAccount/web", "ConfigMap/b", "ConfigMap/a", "Service/web", "Deployment/web", "Shop/shop",
	}
	if !slices.Equal(order, want) {
		t.Errorf("order:\n got %v\nwant %v", order, want)
	}
}

func TestSystemNamespacesAreOffLimits(t *testing.T) {
	for _, name := range []string{"kube-system", "kube-public", "kube-node-lease", "local-path-storage"} {
		if !isSystem(name) {
			t.Errorf("%s is not protected", name)
		}
	}
	for _, name := range []string{"default", "shop", "kube-shop"} {
		if isSystem(name) {
			t.Errorf("%s is treated as a system namespace", name)
		}
	}
}

func TestRolledOutMeansTheLatestPodsOnly(t *testing.T) {
	one := int32(1)
	d := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Spec: appsv1.DeploymentSpec{Replicas: &one}}
	for name, test := range map[string]struct {
		status appsv1.DeploymentStatus
		want   bool
	}{
		"not seen yet":      {appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, false},
		"old pod still up":  {appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1}, false},
		"new pod not ready": {appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1}, false},
		"done":              {appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, true},
	} {
		d.Status = test.status
		if got := rolledOut(d); got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
