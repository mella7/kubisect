package verdict

import (
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"

	"github.com/mella7/kubisect/internal/manifest"
)

// Applied is what happened to the objects of a config.
type Applied struct {
	Rejections []Rejection
	// Skipped objects cannot exist in the sandbox: it has no such kind, or they would change
	// the cluster itself.
	Skipped []manifest.Key
	// Warnings are about misspelled fields, which the API server drops without an error.
	Warnings []string
}

// Rejection is an object the API server refused, with its reason.
type Rejection struct {
	Object  manifest.Key
	Message string
}

// State is everything about a running app that a verdict is based on, read at one moment.
type State struct {
	Pods         []corev1.Pod                   `json:"pods,omitempty"`
	Deployments  []appsv1.Deployment            `json:"deployments,omitempty"`
	ReplicaSets  []appsv1.ReplicaSet            `json:"replicaSets,omitempty"`
	StatefulSets []appsv1.StatefulSet           `json:"statefulSets,omitempty"`
	DaemonSets   []appsv1.DaemonSet             `json:"daemonSets,omitempty"`
	Jobs         []batchv1.Job                  `json:"jobs,omitempty"`
	Claims       []corev1.PersistentVolumeClaim `json:"claims,omitempty"`
	Services     []corev1.Service               `json:"services,omitempty"`
	Slices       []discoveryv1.EndpointSlice    `json:"slices,omitempty"`
	Events       []corev1.Event                 `json:"events,omitempty"`
}
