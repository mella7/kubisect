package manifest

import "fmt"

// At follows fields down a tree. It returns nil when the way is blocked.
func At(node any, fields ...string) any {
	for _, field := range fields {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node = m[field]
	}
	return node
}

// Map returns the map at the end of the fields, or nil.
func Map(node any, fields ...string) map[string]any {
	m, _ := At(node, fields...).(map[string]any)
	return m
}

// Maps returns the maps inside the list at the end of the fields.
func Maps(node any, fields ...string) []map[string]any {
	list, _ := At(node, fields...).([]any)
	var all []map[string]any
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			all = append(all, m)
		}
	}
	return all
}

// Text returns the value at the end of the fields as text, or "" when there is none.
func Text(node any, fields ...string) string {
	value := At(node, fields...)
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

// PodTemplate returns the part of an object that describes its pods, or nil when it has none.
func (o Object) PodTemplate() map[string]any {
	switch o.Key.Kind {
	case "Pod":
		return o.Body
	case "CronJob":
		return Map(o.Body, "spec", "jobTemplate", "spec", "template")
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "ReplicationController", "Job":
		return Map(o.Body, "spec", "template")
	}
	return nil
}

// PodSpec returns the pod spec inside an object, or nil when it has none.
func (o Object) PodSpec() map[string]any { return Map(o.PodTemplate(), "spec") }

// Containers returns the init containers and containers of a pod spec.
func Containers(podSpec map[string]any) []map[string]any {
	return append(Maps(podSpec, "initContainers"), Maps(podSpec, "containers")...)
}
