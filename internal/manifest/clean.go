package manifest

import (
	"encoding/base64"
	"slices"
	"strings"
	"unicode/utf8"
)

// Clean removes everything that is not the user's own configuration, so that output of
// "kubectl get -o yaml" can be compared with files from a repository.
func Clean(set *Set) {
	var kept []Object
	var hooks []string
	for _, o := range set.Objects {
		if madeByCluster(o) {
			continue
		}
		if skippedHook(o) {
			hooks = append(hooks, o.Key.String())
			continue
		}
		dropNulls(o.Body)
		cleanMetadata(o.Body)
		delete(o.Body, "status")
		if spec, ok := o.Body["spec"].(map[string]any); ok {
			cleanSpec(o.Key.Kind, spec)
		}
		if o.Key.Kind == "Secret" {
			readSecretAsText(o.Body)
		}
		kept = append(kept, o)
	}
	set.Objects = kept
	if len(hooks) > 0 {
		set.Notes = append(set.Notes, "skipped Helm hooks that do not run on install: "+strings.Join(hooks, ", "))
	}
}

func madeByCluster(o Object) bool {
	switch o.Key.Kind {
	case "Event", "Endpoints", "EndpointSlice", "Lease", "Node", "ControllerRevision":
		return true
	case "ConfigMap":
		if o.Key.Name == "kube-root-ca.crt" {
			return true
		}
	case "Secret":
		if o.Body["type"] == "kubernetes.io/service-account-token" {
			return true
		}
	case "Service":
		if o.Key.Name == "kubernetes" {
			return true
		}
	}
	metadata, _ := o.Body["metadata"].(map[string]any)
	owners, _ := metadata["ownerReferences"].([]any)
	for _, owner := range owners {
		if owner, ok := owner.(map[string]any); ok && owner["controller"] == true {
			return true
		}
	}
	return false
}

// skippedHook tells whether this is a Helm hook that "helm install" would not run. "helm
// template" prints them all, including the test pods.
func skippedHook(o Object) bool {
	metadata, _ := o.Body["metadata"].(map[string]any)
	annotations, _ := metadata["annotations"].(map[string]any)
	hook, _ := annotations["helm.sh/hook"].(string)
	if hook == "" {
		return false
	}
	for when := range strings.SplitSeq(hook, ",") {
		if slices.Contains([]string{"pre-install", "post-install", "pre-upgrade", "post-upgrade"}, strings.TrimSpace(when)) {
			return false
		}
	}
	return true
}

var serverAnnotations = []string{
	"kubectl.kubernetes.io/last-applied-configuration",
	"kubectl.kubernetes.io/restartedAt",
	"deployment.kubernetes.io/revision",
	"deprecated.daemonset.template.generation",
	"pv.kubernetes.io/bind-completed",
	"pv.kubernetes.io/bound-by-controller",
	"volume.beta.kubernetes.io/storage-provisioner",
	"volume.kubernetes.io/storage-provisioner",
	"volume.kubernetes.io/selected-node",
}

func cleanMetadata(body map[string]any) {
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		return
	}
	for _, field := range []string{
		"uid", "resourceVersion", "generation", "creationTimestamp", "deletionTimestamp",
		"deletionGracePeriodSeconds", "managedFields", "selfLink", "ownerReferences",
	} {
		delete(metadata, field)
	}
	if annotations, ok := metadata["annotations"].(map[string]any); ok {
		for _, name := range serverAnnotations {
			delete(annotations, name)
		}
		if len(annotations) == 0 {
			delete(metadata, "annotations")
		}
	}
}

func cleanSpec(kind string, spec map[string]any) {
	switch kind {
	case "Service":
		if spec["clusterIP"] != "None" {
			delete(spec, "clusterIP")
		}
		for _, field := range []string{"clusterIPs", "ipFamilies", "ipFamilyPolicy", "healthCheckNodePort"} {
			delete(spec, field)
		}
	case "PersistentVolumeClaim":
		delete(spec, "volumeName")
	case "Pod":
		delete(spec, "nodeName")
	case "CronJob":
		if job, ok := spec["jobTemplate"].(map[string]any); ok {
			cleanMetadata(job)
			if jobSpec, ok := job["spec"].(map[string]any); ok {
				cleanSpec("Job", jobSpec)
			}
		}
	}
	if template, ok := spec["template"].(map[string]any); ok {
		cleanMetadata(template)
	}
	claims, _ := spec["volumeClaimTemplates"].([]any)
	for _, claim := range claims {
		if claim, ok := claim.(map[string]any); ok {
			cleanMetadata(claim)
			delete(claim, "status")
		}
	}
}

// dropNulls removes fields set to null. To the API server they are the same as absent.
func dropNulls(node any) {
	switch node := node.(type) {
	case map[string]any:
		for field, value := range node {
			if value == nil {
				delete(node, field)
				continue
			}
			dropNulls(value)
		}
	case []any:
		for _, value := range node {
			dropNulls(value)
		}
	}
}

// readSecretAsText moves readable values from data to stringData. The two are equivalent, and
// comparing text shows which line of an embedded config file differs.
func readSecretAsText(body map[string]any) {
	data, _ := body["data"].(map[string]any)
	text, _ := body["stringData"].(map[string]any)
	if text == nil {
		text = map[string]any{}
	}
	for key, value := range data {
		encoded, _ := value.(string)
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil || !utf8.Valid(decoded) || slices.Contains(decoded, 0) {
			continue
		}
		if _, overridden := text[key]; !overridden {
			text[key] = string(decoded)
		}
		delete(data, key)
	}
	if len(text) > 0 {
		body["stringData"] = text
	}
	if len(data) == 0 {
		delete(body, "data")
	}
}
