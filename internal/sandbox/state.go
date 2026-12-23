package sandbox

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mella7/kubisect/internal/verdict"
)

// State reads how the app is doing.
func (s *Sandbox) State(ctx context.Context) (verdict.State, error) {
	var state verdict.State
	for namespace := range s.namespaces {
		if err := retry(ctx, func() error { return s.readNamespace(ctx, namespace, &state) }); err != nil {
			return state, err
		}
	}
	return state, nil
}

func (s *Sandbox) readNamespace(ctx context.Context, namespace string, state *verdict.State) error {
	all := metav1.ListOptions{}
	pods, err := s.client.CoreV1().Pods(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	deployments, err := s.client.AppsV1().Deployments(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	replicaSets, err := s.client.AppsV1().ReplicaSets(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	statefulSets, err := s.client.AppsV1().StatefulSets(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	daemonSets, err := s.client.AppsV1().DaemonSets(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	jobs, err := s.client.BatchV1().Jobs(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	claims, err := s.client.CoreV1().PersistentVolumeClaims(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	services, err := s.client.CoreV1().Services(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	slices, err := s.client.DiscoveryV1().EndpointSlices(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	events, err := s.client.CoreV1().Events(namespace).List(ctx, all)
	if err != nil {
		return err
	}
	state.Pods = append(state.Pods, pods.Items...)
	state.Deployments = append(state.Deployments, deployments.Items...)
	state.ReplicaSets = append(state.ReplicaSets, replicaSets.Items...)
	state.StatefulSets = append(state.StatefulSets, statefulSets.Items...)
	state.DaemonSets = append(state.DaemonSets, daemonSets.Items...)
	state.Jobs = append(state.Jobs, jobs.Items...)
	state.Claims = append(state.Claims, claims.Items...)
	state.Services = append(state.Services, services.Items...)
	state.Slices = append(state.Slices, slices.Items...)
	state.Events = append(state.Events, events.Items...)
	return nil
}

// Log returns the last lines a container wrote, or those of its previous run. A container
// that never ran has an empty log.
func (s *Sandbox) Log(ctx context.Context, from verdict.Source) (string, error) {
	lines, bytes := int64(60), int64(64<<10)
	stream, err := s.client.CoreV1().Pods(from.Namespace).GetLogs(from.Pod, &corev1.PodLogOptions{
		Container: from.Container, Previous: from.Previous, TailLines: &lines, LimitBytes: &bytes,
	}).Stream(ctx)
	if apierrors.IsBadRequest(err) || apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer stream.Close()
	text, err := io.ReadAll(stream)
	return string(text), err
}

// Refuses tells whether a Service leads to a pod that does not listen on the target port. The
// API server makes the connection. Any answer counts, also one that is not HTTP.
func (s *Sandbox) Refuses(ctx context.Context, namespace, service string, port int32) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := s.client.CoreV1().RESTClient().Get().Namespace(namespace).Resource("services").
		Name(fmt.Sprintf("%s:%d", service, port)).SubResource("proxy").Do(ctx).Error()
	return err != nil && strings.Contains(err.Error(), "connection refused"), nil
}
