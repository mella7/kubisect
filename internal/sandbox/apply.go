package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

type reference struct {
	resource        schema.GroupVersionResource
	namespace, name string
}

// applyOrder puts objects before the ones that need them. Kinds that are not listed go last.
var applyOrder = []string{
	"Namespace", "CustomResourceDefinition", "PriorityClass", "StorageClass", "RuntimeClass",
	"IngressClass", "ResourceQuota", "LimitRange", "NetworkPolicy", "ServiceAccount", "Secret",
	"ConfigMap", "PersistentVolume", "PersistentVolumeClaim", "ClusterRole", "ClusterRoleBinding",
	"Role", "RoleBinding", "Service", "DaemonSet", "Pod", "ReplicaSet", "Deployment",
	"StatefulSet", "Job", "CronJob", "Ingress",
}

func inOrder(objects []manifest.Object) []manifest.Object {
	rank := func(o manifest.Object) int {
		if i := slices.Index(applyOrder, o.Key.Kind); i >= 0 {
			return i
		}
		return len(applyOrder)
	}
	sorted := slices.Clone(objects)
	slices.SortStableFunc(sorted, func(a, b manifest.Object) int { return cmp.Compare(rank(a), rank(b)) })
	return sorted
}

// Apply creates every object of the set. The sandbox has to be empty: this does not update.
func (s *Sandbox) Apply(ctx context.Context, set *manifest.Set) (verdict.Applied, error) {
	if err := s.checkMarker(ctx); err != nil {
		return verdict.Applied{}, err
	}
	s.warnings.take()
	var applied verdict.Applied
	for _, o := range inOrder(set.Objects) {
		refused, skipped, err := s.applyOne(ctx, o)
		switch {
		case err != nil:
			return applied, fmt.Errorf("%s: %w", o.Key, err)
		case refused != "":
			applied.Rejections = append(applied.Rejections, verdict.Rejection{Object: o.Key, Message: refused})
		case skipped:
			applied.Skipped = append(applied.Skipped, o.Key)
		}
	}
	applied.Warnings = s.warnings.take()
	return applied, nil
}

func (s *Sandbox) applyOne(ctx context.Context, o manifest.Object) (refused string, skipped bool, err error) {
	if isSystem(o.Key.Namespace) || o.Key.Kind == "Namespace" && isSystem(o.Key.Name) {
		return "", true, nil
	}
	if o.Key.Kind == "Namespace" && o.Key.Group == "" {
		return "", false, s.applyNamespace(ctx, o)
	}
	object := &unstructured.Unstructured{Object: manifest.DeepCopy(o.Body).(map[string]any)}
	kind := object.GroupVersionKind()
	mapping, err := s.mapper.RESTMapping(kind.GroupKind(), kind.Version)
	if meta.IsNoMatchError(err) {
		if s.knowsGroup(kind.Group) {
			return fmt.Sprintf("no kind %q in version %q", kind.Kind, kind.GroupVersion()), false, nil
		}
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}

	var client dynamic.ResourceInterface = s.dynamic.Resource(mapping.Resource)
	target := reference{resource: mapping.Resource, name: o.Key.Name}
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		target.namespace = cmp.Or(o.Key.Namespace, manifest.DefaultNamespace)
		if err := s.ensureNamespace(ctx, target.namespace); err != nil {
			return "", false, err
		}
		client = s.dynamic.Resource(mapping.Resource).Namespace(target.namespace)
	} else {
		object.SetNamespace("")
	}

	err = retry(ctx, func() error {
		_, err := client.Create(ctx, object, metav1.CreateOptions{FieldValidation: metav1.FieldValidationWarn})
		return err
	})
	switch {
	case err == nil:
		if o.Key.Kind == "CustomResourceDefinition" {
			return "", false, s.waitForKind(ctx, o)
		}
		s.created = append(s.created, target)
		return "", false, nil
	case apierrors.IsAlreadyExists(err):
		// Either a definition that an earlier experiment made, or something that belongs to
		// the cluster, such as the default service account.
		if o.Key.Kind == "ServiceAccount" || o.Key.Kind == "CustomResourceDefinition" {
			return "", false, replace(ctx, client, object)
		}
		return "", true, nil
	case isRefusal(err):
		return err.Error(), false, nil
	}
	return "", false, err
}

func isRefusal(err error) bool {
	return slices.Contains([]metav1.StatusReason{
		metav1.StatusReasonInvalid, metav1.StatusReasonForbidden, metav1.StatusReasonBadRequest,
		metav1.StatusReasonNotFound, metav1.StatusReasonMethodNotAllowed, metav1.StatusReasonRequestEntityTooLarge,
	}, apierrors.ReasonForError(err))
}

func replace(ctx context.Context, client dynamic.ResourceInterface, object *unstructured.Unstructured) error {
	return retry(ctx, func() error {
		current, err := client.Get(ctx, object.GetName(), metav1.GetOptions{})
		if err != nil {
			return err
		}
		object.SetResourceVersion(current.GetResourceVersion())
		_, err = client.Update(ctx, object, metav1.UpdateOptions{})
		return err
	})
}

func (s *Sandbox) knowsGroup(group string) bool {
	if group == "" {
		return true
	}
	groups, err := s.discovery.ServerGroups()
	return err == nil && slices.ContainsFunc(groups.Groups, func(g metav1.APIGroup) bool { return g.Name == group })
}

// Knows tells whether objects of this kind can exist in the sandbox.
func (s *Sandbox) Knows(key manifest.Key) bool { return s.knowsGroup(key.Group) }

// waitForKind waits until objects of a new custom kind can be created.
func (s *Sandbox) waitForKind(ctx context.Context, o manifest.Object) error {
	spec, _ := o.Body["spec"].(map[string]any)
	names, _ := spec["names"].(map[string]any)
	group, _ := spec["group"].(string)
	kind, _ := names["kind"].(string)
	for range 100 {
		s.mapper.Reset()
		if _, err := s.mapper.RESTMapping(schema.GroupKind{Group: group, Kind: kind}); err == nil {
			return nil
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("kind %s did not become available", kind)
}

func (s *Sandbox) ensureNamespace(ctx context.Context, name string) error {
	if s.namespaces[name] {
		return nil
	}
	err := retry(ctx, func() error {
		_, err := s.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		return err
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	// Pods are refused until the namespace has its service account.
	for range 200 {
		if _, err := s.client.CoreV1().ServiceAccounts(name).Get(ctx, "default", metav1.GetOptions{}); err == nil {
			s.namespaces[name] = true
			return nil
		}
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return err
		}
	}
	return errors.New("namespace " + name + " got no service account")
}

// applyNamespace sets the labels, which decide for example how strict pod security is.
// Namespaces stay between experiments, because deleting one takes longer than most of them.
func (s *Sandbox) applyNamespace(ctx context.Context, o manifest.Object) error {
	if err := s.ensureNamespace(ctx, o.Key.Name); err != nil {
		return err
	}
	object := unstructured.Unstructured{Object: o.Body}
	s.labelled[o.Key.Name] = true
	return s.setNamespaceLabels(ctx, o.Key.Name, object.GetLabels(), object.GetAnnotations())
}

func (s *Sandbox) setNamespaceLabels(ctx context.Context, name string, labels, annotations map[string]string) error {
	return retry(ctx, func() error {
		namespace, err := s.client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		namespace.Labels, namespace.Annotations = labels, annotations
		_, err = s.client.CoreV1().Namespaces().Update(ctx, namespace, metav1.UpdateOptions{})
		return err
	})
}

// Reset removes everything Apply created, and everything the app created since. It returns
// once the names can be used again.
func (s *Sandbox) Reset(ctx context.Context) error {
	if len(s.created) == 0 && len(s.namespaces) == 0 {
		return nil
	}
	if err := s.checkMarker(ctx); err != nil {
		return err
	}
	for _, target := range slices.Backward(s.created) {
		if err := s.remove(ctx, target); err != nil {
			return err
		}
	}
	for namespace := range s.labelled {
		if err := s.setNamespaceLabels(ctx, namespace, nil, nil); err != nil {
			return err
		}
		delete(s.labelled, namespace)
	}
	for try := 0; ; try++ {
		left := 0
		for namespace := range s.namespaces {
			n, err := s.sweep(ctx, namespace)
			if err != nil {
				return err
			}
			left += n
		}
		for _, target := range s.created {
			err := retry(ctx, func() error {
				_, err := s.dynamic.Resource(target.resource).Namespace(target.namespace).Get(ctx, target.name, metav1.GetOptions{})
				return err
			})
			if !apierrors.IsNotFound(err) {
				left++
			}
		}
		if left == 0 {
			s.created = nil
			return nil
		}
		if try >= 300 {
			return fmt.Errorf("could not empty the sandbox, %d objects are left", left)
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
}

func deleteNow() metav1.DeleteOptions {
	zero, background := int64(0), metav1.DeletePropagationBackground
	return metav1.DeleteOptions{GracePeriodSeconds: &zero, PropagationPolicy: &background}
}

func (s *Sandbox) remove(ctx context.Context, target reference) error {
	err := retry(ctx, func() error {
		return s.dynamic.Resource(target.resource).Namespace(target.namespace).Delete(ctx, target.name, deleteNow())
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// sweep deletes everything in a namespace except what every namespace has. It returns how
// many objects were still there.
func (s *Sandbox) sweep(ctx context.Context, namespace string) (left int, err error) {
	resources, err := s.sweepable()
	if err != nil {
		return 0, err
	}
	for _, resource := range resources {
		client := s.dynamic.Resource(resource).Namespace(namespace)
		var list *unstructured.UnstructuredList
		err := retry(ctx, func() (err error) {
			list, err = client.List(ctx, metav1.ListOptions{})
			return err
		})
		if apierrors.IsNotFound(err) || apierrors.IsMethodNotSupported(err) {
			continue
		}
		if err != nil {
			return left, err
		}
		for _, item := range list.Items {
			if comesWithNamespace(item.GetKind(), item.GetName(), namespace) {
				continue
			}
			left++
			if item.GetDeletionTimestamp() != nil && item.GetKind() != "Pod" {
				continue
			}
			if err := s.remove(ctx, reference{resource, namespace, item.GetName()}); err != nil {
				return left, err
			}
		}
	}
	return left, nil
}

func comesWithNamespace(kind, name, namespace string) bool {
	switch kind {
	case "ConfigMap":
		return name == "kube-root-ca.crt"
	case "ServiceAccount":
		return name == "default"
	case "Service", "Endpoints", "EndpointSlice":
		return namespace == manifest.DefaultNamespace && name == "kubernetes"
	}
	return false
}

// sweepable lists the kinds an app can leave behind in a namespace.
func (s *Sandbox) sweepable() ([]schema.GroupVersionResource, error) {
	lists, err := discovery.ServerPreferredNamespacedResources(s.discovery)
	if err != nil && len(lists) == 0 {
		return nil, err
	}
	var all []schema.GroupVersionResource
	for _, list := range lists {
		version, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			return nil, err
		}
		for _, r := range list.APIResources {
			// Endpoints are deprecated and only mirror EndpointSlices. Events are listed twice.
			if r.Kind == "Endpoints" || r.Kind == "Event" && version.Group != "" {
				continue
			}
			if slices.Contains(r.Verbs, "list") && slices.Contains(r.Verbs, "delete") {
				all = append(all, version.WithResource(r.Name))
			}
		}
	}
	return all, nil
}

// clear empties a cluster that an earlier run left in an unknown state.
func (s *Sandbox) clear(ctx context.Context) error {
	namespaces, err := s.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, namespace := range namespaces.Items {
		if !isSystem(namespace.Name) {
			s.namespaces[namespace.Name] = true
			s.labelled[namespace.Name] = true
		}
	}
	return s.Reset(ctx)
}

// warnings collects what the API server says about misspelled and repeated fields.
type warnings struct {
	sync.Mutex
	texts []string
}

// HandleWarningHeader implements rest.WarningHandler.
func (w *warnings) HandleWarningHeader(_ int, _ string, text string) {
	if !strings.HasPrefix(text, "unknown field") && !strings.HasPrefix(text, "duplicate field") {
		return
	}
	w.Lock()
	defer w.Unlock()
	if !slices.Contains(w.texts, text) {
		w.texts = append(w.texts, text)
	}
}

func (w *warnings) take() []string {
	w.Lock()
	defer w.Unlock()
	texts := w.texts
	w.texts = nil
	return texts
}
