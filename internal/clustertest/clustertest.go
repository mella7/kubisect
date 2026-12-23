// Package clustertest has a cluster for tests that only pretends to run apps.
package clustertest

import (
	"context"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

// Cluster runs every Deployment as one pod. The pod works, or crashes at once.
type Cluster struct {
	// Crash returns the log of the crash for this config, or "" when the app works.
	Crash func(config *manifest.Set) string
	// Local lists the images that this machine has.
	Local []string
	// Err makes every experiment go wrong.
	Err error

	// Applied holds every config that was run.
	Applied []*manifest.Set
	Closed  bool
}

func (c *Cluster) Reset(context.Context) error { return c.Err }

func (c *Cluster) Apply(_ context.Context, config *manifest.Set) (verdict.Applied, error) {
	c.Applied = append(c.Applied, config)
	return verdict.Applied{}, nil
}

func (c *Cluster) State(context.Context) (verdict.State, error) {
	var state verdict.State
	config := c.Applied[len(c.Applied)-1]
	crashed := c.Crash(config) != ""
	for _, o := range config.Objects {
		if o.Key.Kind != "Deployment" {
			continue
		}
		meta := func(name string, owner string) metav1.ObjectMeta {
			m := metav1.ObjectMeta{Name: name, Namespace: o.Key.Namespace, UID: types.UID(name)}
			if owner != "" {
				yes := true
				m.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: owner, UID: types.UID(owner), Controller: &yes}}
			}
			return m
		}
		set := meta(o.Key.Name+"-1", o.Key.Name)
		set.OwnerReferences[0].Kind = "Deployment"
		deployment := appsv1.Deployment{ObjectMeta: meta(o.Key.Name, "")}
		pod := corev1.Pod{ObjectMeta: meta(o.Key.Name+"-1-x", o.Key.Name+"-1"), Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		container := corev1.ContainerStatus{Name: manifest.Text(manifest.Containers(o.PodSpec())[0], "name")}
		if crashed {
			container.State.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}
		} else {
			container.State.Running, container.Ready = &corev1.ContainerStateRunning{}, true
			deployment.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{container}
		state.Deployments = append(state.Deployments, deployment)
		state.ReplicaSets = append(state.ReplicaSets, appsv1.ReplicaSet{ObjectMeta: set})
		state.Pods = append(state.Pods, pod)
	}
	return state, nil
}

func (c *Cluster) Log(context.Context, verdict.Source) (string, error) {
	return c.Crash(c.Applied[len(c.Applied)-1]), nil
}

func (c *Cluster) Refuses(context.Context, string, string, int32) (bool, error) { return false, nil }

func (c *Cluster) Knows(manifest.Key) bool { return true }

func (c *Cluster) Kubeconfig() string { return "/tmp/sandbox.kubeconfig" }

func (c *Cluster) LoadImages(_ context.Context, images []string) (copied []string) {
	for _, image := range images {
		if slices.Contains(c.Local, image) {
			copied = append(copied, image)
		}
	}
	return copied
}

func (c *Cluster) Close() error {
	c.Closed = true
	return nil
}
