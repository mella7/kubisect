// Package adapt makes a production config runnable in a one-node cluster on a laptop.
//
// Both configs go through the same changes, so a difference that disappears here is one the
// sandbox cannot test. The caller finds those by comparing, and tells the user.
package adapt

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/mella7/kubisect/internal/manifest"
)

// Options describe the sandbox.
type Options struct {
	// Knows tells whether the sandbox has this kind of object.
	Knows func(manifest.Key) bool
	// AllowEgress is set when pods may use the network outside of the cluster.
	AllowEgress bool
}

// Adapter prepares configs for the sandbox.
type Adapter struct {
	options Options
	// elsewhere holds the kinds that the good config refers to without bringing them along.
	elsewhere map[string]bool
}

// New looks at the good config to learn what is managed outside of the files.
func New(good *manifest.Set, options Options) *Adapter {
	a := &Adapter{options: options, elsewhere: map[string]bool{}}
	for _, need := range needs(good) {
		if _, there := good.Get(need.object); !there {
			a.elsewhere[need.object.Kind] = true
		}
	}
	return a
}

// These need cloud hardware, several nodes or a controller that a plain cluster lacks. The
// admission ones would also get between kubisect and the cluster.
var notHere = []string{
	"APIService", "CSIDriver", "HorizontalPodAutoscaler", "MutatingAdmissionPolicy",
	"MutatingAdmissionPolicyBinding", "MutatingWebhookConfiguration", "Node", "PersistentVolume",
	"PriorityClass", "RuntimeClass", "StorageClass", "ValidatingAdmissionPolicy",
	"ValidatingAdmissionPolicyBinding", "ValidatingWebhookConfiguration",
}

// Adapt returns a copy of the config that fits the sandbox, and notes on what was changed.
func (a *Adapter) Adapt(set *manifest.Set) (*manifest.Set, []string) {
	groups := map[string]bool{}
	for _, o := range set.Objects {
		if o.Key.Kind == "CustomResourceDefinition" {
			groups[manifest.Text(o.Body, "spec", "group")] = true
		}
	}
	var log notes
	adapted := &manifest.Set{}
	for _, o := range set.Clone().Objects {
		if slices.Contains(notHere, o.Key.Kind) || !a.options.Knows(o.Key) && !groups[o.Key.Group] {
			log.add("left out, a plain cluster cannot run them", o.Key.String())
			continue
		}
		a.adapt(o, &log)
		adapted.Objects = append(adapted.Objects, o)
	}
	a.makeUp(adapted, &log)
	return adapted, log.lines()
}

func (a *Adapter) adapt(o manifest.Object, log *notes) {
	name := o.Key.String()
	delete(manifest.Map(o.Body, "metadata"), "finalizers") // nobody here would clear them
	spec := manifest.Map(o.Body, "spec")

	switch o.Key.Kind {
	case "Deployment", "StatefulSet", "ReplicaSet":
		if replicas, ok := spec["replicas"].(int64); ok && replicas > 1 {
			spec["replicas"] = int64(1)
			log.add("replicas set to 1", fmt.Sprintf("%s (was %d)", name, replicas))
		}
		delete(spec, "minReadySeconds") // only makes every experiment slower
	case "CronJob":
		spec["suspend"] = true
		log.add("cron jobs suspended", name)
	case "PersistentVolumeClaim":
		useLocalStorage(spec, name, log)
	}
	for _, claim := range manifest.Maps(spec, "volumeClaimTemplates") {
		useLocalStorage(manifest.Map(claim, "spec"), name, log)
	}
	if pod := o.PodSpec(); pod != nil {
		a.adaptPod(pod, name, log)
	}
}

func (a *Adapter) adaptPod(pod map[string]any, name string, log *notes) {
	if removeAll(pod, "nodeSelector", "affinity", "topologySpreadConstraints", "nodeName", "schedulerName") {
		log.add("rules for choosing a node removed", name)
	}
	if removeAll(pod, "priorityClassName", "priority", "runtimeClassName", "overhead", "resourceClaims") {
		log.add("priority and runtime classes removed", name)
	}
	if pod["hostNetwork"] == true && !a.options.AllowEgress {
		delete(pod, "hostNetwork")
		log.add("hostNetwork turned off to keep pods away from your network", name)
	}
	// Containers that fail a probe are asked to stop, and many ignore that until the time is up.
	delete(pod, "terminationGracePeriodSeconds")
	for _, c := range manifest.Containers(pod) {
		for _, name := range []string{"livenessProbe", "startupProbe", "readinessProbe"} {
			probe := manifest.Map(c, name)
			if probe == nil {
				continue
			}
			if name != "readinessProbe" {
				delete(probe, "terminationGracePeriodSeconds")
				pod["terminationGracePeriodSeconds"] = int64(1)
			}
			if seconds, _ := probe["timeoutSeconds"].(int64); seconds < slowAnswer {
				probe["timeoutSeconds"] = int64(slowAnswer)
			}
		}
		if c["imagePullPolicy"] != "Never" {
			c["imagePullPolicy"] = "IfNotPresent" // the same image in every experiment
		}
		if shrink(c) {
			log.add("resource requests lowered, limits kept", name)
		}
	}
}

func removeAll(from map[string]any, fields ...string) bool {
	removed := false
	for _, field := range fields {
		if _, there := from[field]; there {
			delete(from, field)
			removed = true
		}
	}
	return removed
}

// slowAnswer is how many seconds a probe waits at least. How fast an app answers on a laptop
// says nothing about prod.
const slowAnswer = 5

// biggest is what one container may request. Limits stay as they are, because they decide
// whether an app is killed.
var biggest = map[string]resource.Quantity{
	"cpu":    resource.MustParse("10m"),
	"memory": resource.MustParse("16Mi"),
}

func shrink(container map[string]any) (changed bool) {
	resources := manifest.Map(container, "resources")
	if resources == nil {
		return false
	}
	delete(resources, "claims")
	limits, requests := manifest.Map(resources, "limits"), manifest.Map(resources, "requests")
	for _, side := range []map[string]any{limits, requests} {
		for name := range side {
			if _, usual := biggest[name]; !usual {
				delete(side, name) // GPUs, huge pages, disk space
				changed = true
			}
		}
	}
	for name, most := range biggest {
		requested, hasRequest := requests[name]
		limit, hasLimit := limits[name]
		if !hasRequest {
			if !hasLimit {
				continue
			}
			requested = limit // this is what Kubernetes would do
		}
		if quantity, err := resource.ParseQuantity(fmt.Sprint(requested)); err != nil || quantity.Cmp(most) <= 0 {
			continue // a broken quantity is for the API server to refuse
		}
		if requests == nil {
			requests = map[string]any{}
		}
		requests[name] = most.String()
		if quantity, err := resource.ParseQuantity(fmt.Sprint(limit)); hasLimit && err == nil && quantity.Cmp(most) < 0 {
			requests[name] = limit
		}
		changed = true
	}
	for name, side := range map[string]map[string]any{"limits": limits, "requests": requests} {
		if len(side) > 0 {
			resources[name] = side
		} else {
			delete(resources, name)
		}
	}
	if len(resources) == 0 {
		delete(container, "resources")
	}
	return changed
}

func useLocalStorage(claim map[string]any, name string, log *notes) {
	changed := removeAll(claim, "storageClassName", "volumeName", "selector", "dataSource", "dataSourceRef", "volumeAttributesClassName")
	if modes, ok := claim["accessModes"].([]any); !ok || len(modes) != 1 || modes[0] != "ReadWriteOnce" {
		claim["accessModes"] = []any{"ReadWriteOnce"}
		changed = true
	}
	if changed {
		log.add("local storage used", name)
	}
}

// need is an object, and maybe a key in it, that a pod cannot start without.
type need struct {
	object manifest.Key
	field  string
}

func needs(set *manifest.Set) []need {
	var all []need
	for _, o := range set.Objects {
		pod := o.PodSpec()
		if pod == nil {
			continue
		}
		add := func(kind, name string, optional any, fields ...string) {
			if name == "" || optional == true {
				return
			}
			key := manifest.Key{Kind: kind, Namespace: o.Key.Namespace, Name: name}
			all = append(all, need{object: key})
			for _, field := range fields {
				all = append(all, need{object: key, field: field})
			}
		}
		if account := manifest.Text(pod, "serviceAccountName"); account != "default" {
			add("ServiceAccount", account, nil)
		}
		for _, c := range manifest.Containers(pod) {
			for _, env := range manifest.Maps(c, "env") {
				for kind, ref := range map[string]map[string]any{
					"Secret":    manifest.Map(env, "valueFrom", "secretKeyRef"),
					"ConfigMap": manifest.Map(env, "valueFrom", "configMapKeyRef"),
				} {
					add(kind, manifest.Text(ref, "name"), ref["optional"], manifest.Text(ref, "key"))
				}
			}
			for _, from := range manifest.Maps(c, "envFrom") {
				add("Secret", manifest.Text(from, "secretRef", "name"), manifest.At(from, "secretRef", "optional"))
				add("ConfigMap", manifest.Text(from, "configMapRef", "name"), manifest.At(from, "configMapRef", "optional"))
			}
		}
		for _, volume := range manifest.Maps(pod, "volumes") {
			add("PersistentVolumeClaim", manifest.Text(volume, "persistentVolumeClaim", "claimName"), nil)
			for _, source := range append(manifest.Maps(volume, "projected", "sources"), volume) {
				secret, configMap := manifest.Map(source, "secret"), manifest.Map(source, "configMap")
				add("Secret", manifest.Text(secret, "secretName")+manifest.Text(secret, "name"), secret["optional"], itemKeys(secret)...)
				add("ConfigMap", manifest.Text(configMap, "name"), configMap["optional"], itemKeys(configMap)...)
			}
		}
	}
	return all
}

func itemKeys(source map[string]any) []string {
	var keys []string
	for _, item := range manifest.Maps(source, "items") {
		keys = append(keys, manifest.Text(item, "key"))
	}
	return keys
}

// makeUp creates what the pods need and the files do not have, if the good config also relies
// on such things from elsewhere. Otherwise something missing is a real mistake.
func (a *Adapter) makeUp(set *manifest.Set, log *notes) {
	made := map[manifest.Key][]string{}
	var order []manifest.Key
	for _, need := range needs(set) {
		if !a.elsewhere[need.object.Kind] {
			continue
		}
		_, there := set.Get(need.object)
		_, mine := made[need.object]
		if there && !mine {
			continue
		}
		if !there {
			set.Put(madeUp(need.object))
			made[need.object] = nil
			order = append(order, need.object)
		}
		if need.field != "" && !slices.Contains(made[need.object], need.field) {
			made[need.object] = append(made[need.object], need.field)
			o, _ := set.Get(need.object)
			values := manifest.Map(o.Body, "data")
			if need.object.Kind == "Secret" {
				values = manifest.Map(o.Body, "stringData")
			}
			values[need.field] = "kubisect"
		}
	}
	for _, key := range order {
		what := key.String()
		if fields := made[key]; len(fields) > 0 {
			what += " (" + strings.Join(fields, ", ") + ")"
		}
		log.add("not in your files, made up for the test", what)
	}
}

func madeUp(key manifest.Key) manifest.Object {
	body := map[string]any{
		"apiVersion": "v1",
		"kind":       key.Kind,
		"metadata":   map[string]any{"name": key.Name, "namespace": key.Namespace},
	}
	switch key.Kind {
	case "Secret":
		body["stringData"] = map[string]any{}
	case "ConfigMap":
		body["data"] = map[string]any{}
	case "PersistentVolumeClaim":
		body["spec"] = map[string]any{
			"accessModes": []any{"ReadWriteOnce"},
			"resources":   map[string]any{"requests": map[string]any{"storage": "1Gi"}},
		}
	}
	return manifest.Object{Key: key, Body: body}
}

// notes groups what was changed by reason.
type notes struct {
	reasons []string
	objects map[string][]string
}

func (n *notes) add(reason, object string) {
	if n.objects == nil {
		n.objects = map[string][]string{}
	}
	if _, known := n.objects[reason]; !known {
		n.reasons = append(n.reasons, reason)
	}
	if !slices.Contains(n.objects[reason], object) {
		n.objects[reason] = append(n.objects[reason], object)
	}
}

func (n *notes) lines() []string {
	var lines []string
	for _, reason := range n.reasons {
		objects := n.objects[reason]
		text := strings.Join(objects[:min(len(objects), 5)], ", ")
		if more := len(objects) - 5; more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		lines = append(lines, reason+": "+text)
	}
	return lines
}
