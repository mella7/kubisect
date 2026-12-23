package suspect

import (
	"slices"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

const good = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, labels: {team: a, chart: web-1}}
spec:
  template:
    metadata: {labels: {app: web}}
    spec:
      serviceAccountName: web
      containers:
      - name: web
        image: web:1
        args: [--log=debug, --cache=10]
        env: [{name: MODE, value: fast}, {name: DATABASE_URL, value: "db:5432"}, {name: PASSWORD, valueFrom: {secretKeyRef: {name: db, key: password}}}]
        resources: {limits: {memory: 512Mi, cpu: "1"}}
        readinessProbe: {httpGet: {path: /ready, port: 8080}, periodSeconds: 5}
        securityContext: {runAsUser: 1000}
---
{apiVersion: v1, kind: Service, metadata: {name: web}, spec: {selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: web}, data: {color: blue, workers: "2"}}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: Role, metadata: {name: web}, rules: [{apiGroups: [""], resources: [pods], verbs: [get, list]}]}
`

const bad = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, labels: {team: b, chart: web-2}}
spec:
  template:
    metadata: {labels: {app: web, version: "2"}}
    spec:
      serviceAccountName: web
      containers:
      - name: web
        image: web:2
        args: [--log=info, --cache=99]
        env: [{name: MODE, value: slow}, {name: PASSWORD, valueFrom: {secretKeyRef: {name: db, key: db_password}}}]
        resources: {limits: {memory: 64Mi, cpu: "2"}}
        readinessProbe: {httpGet: {path: /ready, port: 8081}, periodSeconds: 9}
        securityContext: {runAsUser: 1000, readOnlyRootFilesystem: true}
---
{apiVersion: v1, kind: Service, metadata: {name: web}, spec: {selector: {app: web, tier: x}, ports: [{port: 80, targetPort: 8080}]}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: web}, data: {color: red, workers: "8"}}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: Role, metadata: {name: web}, rules: [{apiGroups: [""], resources: [pods], verbs: [get]}]}
`

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func changes(t *testing.T) []delta.Change {
	t.Helper()
	return delta.Compare(parse(t, good), parse(t, bad)).Changes()
}

func TestEvidencePointsToTheRightChange(t *testing.T) {
	crash := func(lines ...string) verdict.Failure {
		return verdict.Failure{Class: verdict.Crash, Workload: "Deployment/web", Container: "web", ExitCode: 1, Log: lines}
	}
	web := func(class verdict.Class, message string) verdict.Failure {
		return verdict.Failure{Class: class, Workload: "Deployment/web", Container: "web", Message: message}
	}
	for want, failure := range map[string]verdict.Failure{
		"containers[web].securityContext.readOnlyRootFilesystem":   crash("OSError: [Errno 30] Read-only file system: '/tmp/x'"),
		"containers[web].env[DATABASE_URL]":                        crash("KeyError: 'DATABASE_URL'"),
		"rules[0].verbs[1]":                                        crash(`pods is forbidden: User "system:serviceaccount:shop:web" cannot list resource "pods"`),
		"containers[web].resources.limits.memory":                  web(verdict.OutOfMemory, ""),
		"containers[web].env[PASSWORD].valueFrom.secretKeyRef.key": web(verdict.Config, "couldn't find key db_password in Secret shop/db"),
		"containers[web].image":                                    web(verdict.Image, "web:2: not found"),
		"containers[web].readinessProbe.httpGet.port":              web(verdict.Readiness, "Readiness probe failed: dial tcp 10.1.1.1:8081: connect: connection refused"),
		"spec.selector.tier":                                       {Class: verdict.Unreachable, Workload: "Service/web", Message: "no ready pod matches its selector app=web,tier=x"},
	} {
		all := changes(t)
		slices.SortStableFunc(all, func(a, b delta.Change) int {
			switch wa, wb := Weight(a, failure), Weight(b, failure); {
			case wa > wb:
				return -1
			case wa < wb:
				return 1
			}
			return 0
		})
		if got := all[0].Path.Short(); got != want {
			t.Errorf("%s: most suspicious is %s (%.1f), want %s", failure.Title(), got, Weight(all[0], failure), want)
		}
	}
}

func TestLabelsAreTheLeastSuspicious(t *testing.T) {
	failure := verdict.Failure{Class: verdict.Crash, Workload: "Deployment/web"}
	for _, c := range changes(t) {
		isLabel := c.Path.Has("labels")
		if weight := Weight(c, failure); isLabel != (weight < 0.5) {
			t.Errorf("%s weighs %.2f", c.Path, weight)
		}
	}
}

// The log rarely quotes a whole line of a config file. The part of it that changed is enough.
func TestChangedWordsInTheEvidenceCount(t *testing.T) {
	file := func(workers, host, timeout string) string {
		return "{apiVersion: v1, kind: ConfigMap, metadata: {name: proxy}, data: {nginx.conf: \"workers " + workers + ";\\nlisten 80;\\nproxy_pass http://" + host + ":8080;\\nlisten 81;\\nkeepalive_timeout " + timeout + ";\\n\"}}"
	}
	compared := delta.Compare(parse(t, file("1", "backend", "75")), parse(t, file("4", "backend-prod", "30")))
	changes := compared.Split(compared.Changes()[0].ID).Changes()
	failure := verdict.Failure{Class: verdict.Crash, Workload: "Deployment/proxy", Log: []string{`nginx: [emerg] host not found in upstream "backend-prod" in /etc/nginx/nginx.conf:3`}}
	if len(changes) != 3 {
		t.Fatalf("%d changes", len(changes))
	}
	if first, second, third := Weight(changes[0], failure), Weight(changes[1], failure), Weight(changes[2], failure); second < 5*first || second < 5*third {
		t.Errorf("weights = %v, %v, %v", first, second, third)
	}
}
