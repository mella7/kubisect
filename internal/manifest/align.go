package manifest

import (
	"fmt"
	"strings"
)

// DefaultNamespace is used when neither side names one, as kubectl apply would.
const DefaultNamespace = "default"

// clusterWide lists the common kinds that live outside of namespaces.
var clusterWide = map[string]bool{
	"APIService": true, "CSIDriver": true, "ClusterIssuer": true, "ClusterRole": true,
	"ClusterRoleBinding": true, "ClusterSecretStore": true, "CustomResourceDefinition": true,
	"GatewayClass": true, "IngressClass": true, "MutatingAdmissionPolicy": true,
	"MutatingAdmissionPolicyBinding": true, "MutatingWebhookConfiguration": true, "Namespace": true,
	"Node": true, "PersistentVolume": true, "PriorityClass": true, "RuntimeClass": true,
	"StorageClass": true, "ValidatingAdmissionPolicy": true, "ValidatingAdmissionPolicyBinding": true,
	"ValidatingWebhookConfiguration": true, "VolumeSnapshotClass": true,
}

// Align puts both sides in the same namespace, so that "web in staging" and "web in prod" are
// compared as the same object. It returns the namespace for objects that did not name one.
func Align(good, bad *Set) (namespace string, notes []string) {
	goodHome, goodSeveral := home(good)
	badHome, badSeveral := home(bad)

	namespace = DefaultNamespace
	if !goodSeveral && !badSeveral {
		switch {
		case badHome != "":
			namespace = badHome
		case goodHome != "":
			namespace = goodHome
		}
		if goodHome != "" && goodHome != namespace {
			rename(good, goodHome, namespace)
			notes = append(notes, fmt.Sprintf("namespace %s is treated as %s, the names of in-cluster services too", goodHome, namespace))
		}
	}
	for _, set := range []*Set{good, bad} {
		for i := range set.Objects {
			o := &set.Objects[i]
			if o.Key.Namespace == "" && !clusterWide[o.Key.Kind] {
				o.Key.Namespace = namespace
				o.Body["metadata"].(map[string]any)["namespace"] = namespace
			}
		}
	}
	return namespace, notes
}

// home returns the one namespace a set lives in, and whether it uses several.
func home(set *Set) (namespace string, several bool) {
	var declared []string
	for _, o := range set.Objects {
		if o.Key.Kind == "Namespace" {
			declared = append(declared, o.Key.Name)
		}
		switch used := o.Key.Namespace; {
		case used == "":
		case namespace == "":
			namespace = used
		case namespace != used:
			return "", true
		}
	}
	if namespace == "" && len(declared) == 1 {
		namespace = declared[0]
	}
	return namespace, false
}

func rename(set *Set, from, to string) {
	for i := range set.Objects {
		o := &set.Objects[i]
		renameIn(o.Body, from, to)
		if o.Key.Namespace == from {
			o.Key.Namespace = to
		}
		if o.Key.Kind == "Namespace" && o.Key.Name == from {
			o.Key.Name = to
			o.Body["metadata"].(map[string]any)["name"] = to
		}
	}
}

func renameIn(node any, from, to string) any {
	switch node := node.(type) {
	case map[string]any:
		for field, value := range node {
			if value == from && (field == "namespace" || field == "kubernetes.io/metadata.name") {
				node[field] = to
				continue
			}
			node[field] = renameIn(value, from, to)
		}
	case []any:
		for i, value := range node {
			node[i] = renameIn(value, from, to)
		}
	case string:
		return strings.ReplaceAll(node, "."+from+".svc", "."+to+".svc")
	}
	return node
}
