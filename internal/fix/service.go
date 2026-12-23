package fix

import (
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

var deadPort = regexp.MustCompile(`^port (\d+) goes to`)

// serviceTarget repairs a Service that selects nothing or sends traffic to a closed port.
func serviceTarget(c Case) []Candidate {
	if c.Symptom.Class != verdict.Unreachable {
		return nil
	}
	i := slices.IndexFunc(c.Bad.Objects, func(o manifest.Object) bool { return o.Key.String() == c.Symptom.Workload })
	if i < 0 {
		return nil
	}
	service := c.Bad.Objects[i]
	selector := manifest.Map(service.Body, "spec", "selector")
	change := func(edit func(spec map[string]any)) *manifest.Set {
		config := c.Bad.Clone()
		edit(child(config.Objects[i].Body, "spec"))
		return config
	}

	var all []Candidate
	for _, o := range c.Bad.Objects {
		labels := manifest.Map(o.PodTemplate(), "metadata", "labels")
		if len(labels) == 0 || o.Key.Namespace != service.Key.Namespace || len(all) == 3 {
			continue
		}
		if m := deadPort.FindStringSubmatch(c.Symptom.Message); m != nil {
			if !selects(selector, labels) {
				continue
			}
			for _, container := range manifest.Maps(o.PodSpec(), "containers") {
				for _, port := range manifest.Maps(container, "ports") {
					all = append(all, Candidate{
						Title: fmt.Sprintf("Send %s to port %v, which %s opens", service.Key, port["containerPort"], container["name"]),
						Config: change(func(spec map[string]any) {
							for _, p := range manifest.Maps(spec, "ports") {
								if fmt.Sprint(p["port"]) == m[1] {
									p["targetPort"] = port["containerPort"]
								}
							}
						}),
					})
				}
			}
			continue
		}
		meant := map[string]any{}
		for name := range selector {
			if value, there := labels[name]; there {
				meant[name] = value
			}
		}
		for _, name := range []string{"app.kubernetes.io/name", "app"} {
			if value, there := labels[name]; there && len(meant) == 0 {
				meant[name] = value
			}
		}
		if len(meant) > 0 && !maps.Equal(meant, selector) {
			all = append(all, Candidate{
				Title:  "Point " + service.Key.String() + " at the pods of " + o.Key.String(),
				Config: change(func(spec map[string]any) { spec["selector"] = meant }),
			})
		}
	}
	return all
}

func selects(selector, labels map[string]any) bool {
	for name, value := range selector {
		if labels[name] != value {
			return false
		}
	}
	return len(selector) > 0
}
