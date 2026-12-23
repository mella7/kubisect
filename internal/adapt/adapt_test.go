package adapt

import (
	"slices"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/manifest"
)

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	manifest.Align(set, set)
	return set
}

// builtIn knows the kinds a plain cluster has.
func builtIn(key manifest.Key) bool {
	return key.Group == "" || key.Group == "apps" || strings.HasSuffix(key.Group, ".k8s.io") || key.Group == "batch" || key.Group == "autoscaling" || key.Group == "policy"
}

func wantYAML(t *testing.T, got *manifest.Set, want string) {
	t.Helper()
	if wanted := parse(t, want).YAML(); got.YAML() != wanted {
		t.Errorf("adapted:\n%s\nwant:\n%s", got.YAML(), wanted)
	}
}

func TestProductionSizedAppFitsOnALaptop(t *testing.T) {
	set := parse(t, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, finalizers: [example.com/protect]}
spec:
  replicas: 12
  template:
    spec:
      nodeSelector: {pool: big}
      affinity: {podAntiAffinity: {}}
      topologySpreadConstraints: [{maxSkew: 1}]
      priorityClassName: critical
      runtimeClassName: gvisor
      hostNetwork: true
      tolerations: [{key: big}]
      containers:
      - name: web
        image: web:1
        imagePullPolicy: Always
        resources:
          requests: {cpu: "4", memory: 16Gi, ephemeral-storage: 10Gi, nvidia.com/gpu: 1}
          limits: {memory: 32Gi, cpu: 5m, nvidia.com/gpu: 1}
      - {name: small, image: small:1, resources: {requests: {cpu: 5m, memory: 8Mi}}}
      - {name: plain, image: plain:1, imagePullPolicy: Never}
`)
	adapted, notes := New(set, Options{Knows: builtIn}).Adapt(set)
	wantYAML(t, adapted, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 1
  template:
    spec:
      tolerations: [{key: big}]
      containers:
      - name: web
        image: web:1
        imagePullPolicy: IfNotPresent
        resources:
          requests: {cpu: 5m, memory: 16Mi}
          limits: {memory: 32Gi, cpu: 5m}
      - {name: small, image: small:1, imagePullPolicy: IfNotPresent, resources: {requests: {cpu: 5m, memory: 8Mi}}}
      - {name: plain, image: plain:1, imagePullPolicy: Never}
`)
	all := strings.Join(notes, "\n")
	for _, want := range []string{"replicas", "requests", "node", "hostNetwork"} {
		if !strings.Contains(all, want) {
			t.Errorf("notes do not mention %q:\n%s", want, all)
		}
	}
	if got := set.Objects[0].Body["spec"].(map[string]any)["replicas"]; got != int64(12) {
		t.Errorf("the original was changed, replicas = %v", got)
	}
}

// Kubernetes takes the limit as request when no request is given, and a 32 GB request does
// not fit either.
func TestLimitWithoutRequestGetsASmallRequest(t *testing.T) {
	set := parse(t, `{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {containers: [{name: a, image: a, resources: {limits: {memory: 32Gi}}}]}}`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	wantYAML(t, adapted, `{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {containers: [{name: a, image: a, imagePullPolicy: IfNotPresent, resources: {limits: {memory: 32Gi}, requests: {memory: 16Mi}}}]}}`)
}

// A container that fails its probe is asked to stop, and many ignore that for 30 seconds.
func TestContainersKilledByAProbeEndAtOnce(t *testing.T) {
	set := parse(t, `
{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {terminationGracePeriodSeconds: 60, containers: [{name: a, image: a, livenessProbe: {terminationGracePeriodSeconds: 90, httpGet: {port: 80}}}]}}
---
{apiVersion: v1, kind: Pod, metadata: {name: b}, spec: {terminationGracePeriodSeconds: 60, containers: [{name: b, image: b}]}}`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	wantYAML(t, adapted, `
{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {terminationGracePeriodSeconds: 1, containers: [{name: a, image: a, imagePullPolicy: IfNotPresent, livenessProbe: {httpGet: {port: 80}, timeoutSeconds: 5}}]}}
---
{apiVersion: v1, kind: Pod, metadata: {name: b}, spec: {containers: [{name: b, image: b, imagePullPolicy: IfNotPresent}]}}`)
}

// How fast an app answers on a laptop says nothing about prod.
func TestProbesWaitLongerForAnAnswer(t *testing.T) {
	set := parse(t, `{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {containers: [{name: a, image: a, readinessProbe: {httpGet: {port: 80}}, startupProbe: {timeoutSeconds: 2}, livenessProbe: {timeoutSeconds: 20}}]}}`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	container := manifest.Containers(adapted.Objects[0].PodSpec())[0]
	for probe, want := range map[string]int64{"readinessProbe": 5, "startupProbe": 5, "livenessProbe": 20} {
		if got := manifest.At(container, probe, "timeoutSeconds"); got != want {
			t.Errorf("%s waits for %v seconds, want %d", probe, got, want)
		}
	}
}

func TestScaledToZeroStaysZero(t *testing.T) {
	set := parse(t, `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {replicas: 0}}`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	wantYAML(t, adapted, `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {replicas: 0}}`)
}

func TestStorageUsesTheLocalClass(t *testing.T) {
	set := parse(t, `
{apiVersion: storage.k8s.io/v1, kind: StorageClass, metadata: {name: fast}, provisioner: ebs.csi.aws.com}
---
{apiVersion: v1, kind: PersistentVolume, metadata: {name: pv}, spec: {csi: {driver: ebs.csi.aws.com}}}
---
{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data}, spec: {storageClassName: fast, accessModes: [ReadWriteMany], dataSource: {kind: VolumeSnapshot}, resources: {requests: {storage: 500Gi}}}}
---
{apiVersion: apps/v1, kind: StatefulSet, metadata: {name: db}, spec: {volumeClaimTemplates: [{metadata: {name: data}, spec: {storageClassName: fast, accessModes: [ReadWriteOnce]}}]}}
`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	wantYAML(t, adapted, `
{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data}, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 500Gi}}}}
---
{apiVersion: apps/v1, kind: StatefulSet, metadata: {name: db}, spec: {volumeClaimTemplates: [{metadata: {name: data}, spec: {accessModes: [ReadWriteOnce]}}]}}
`)
}

func TestObjectsThatNeedMoreThanAPlainClusterAreSkipped(t *testing.T) {
	set := parse(t, `
{apiVersion: v1, kind: ConfigMap, metadata: {name: keep}}
---
{apiVersion: autoscaling/v2, kind: HorizontalPodAutoscaler, metadata: {name: web}}
---
{apiVersion: monitoring.coreos.com/v1, kind: ServiceMonitor, metadata: {name: web}}
---
{apiVersion: admissionregistration.k8s.io/v1, kind: ValidatingWebhookConfiguration, metadata: {name: hook}}
---
{apiVersion: apiregistration.k8s.io/v1, kind: APIService, metadata: {name: v1.custom}}
`)
	adapted, notes := New(set, Options{Knows: builtIn}).Adapt(set)
	if len(adapted.Objects) != 1 || adapted.Objects[0].Key.Name != "keep" {
		t.Errorf("objects = %v", adapted.Objects)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "ServiceMonitor/web") || !strings.Contains(notes[0], "HorizontalPodAutoscaler/web") {
		t.Errorf("notes = %q", notes)
	}
}

func TestCustomKindsStayWhenTheirDefinitionIsThere(t *testing.T) {
	set := parse(t, `
{apiVersion: apiextensions.k8s.io/v1, kind: CustomResourceDefinition, metadata: {name: shops.example.com}, spec: {group: example.com, names: {kind: Shop}}}
---
{apiVersion: example.com/v1, kind: Shop, metadata: {name: one}}
`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	if len(adapted.Objects) != 2 {
		t.Errorf("%d objects, want both", len(adapted.Objects))
	}
}

func TestCronJobsAreNotStartedByTheClock(t *testing.T) {
	set := parse(t, `{apiVersion: batch/v1, kind: CronJob, metadata: {name: mail}, spec: {schedule: "* * * * *"}}`)
	adapted, _ := New(set, Options{Knows: builtIn}).Adapt(set)
	wantYAML(t, adapted, `{apiVersion: batch/v1, kind: CronJob, metadata: {name: mail}, spec: {schedule: "* * * * *", suspend: true}}`)
}

const needsSecret = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  template:
    spec:
      serviceAccountName: web
      containers:
      - name: web
        image: web:1
        imagePullPolicy: IfNotPresent
        env:
        - {name: PASSWORD, valueFrom: {secretKeyRef: {name: db, key: password}}}
        - {name: EXTRA, valueFrom: {secretKeyRef: {name: extra, key: x, optional: true}}}
        - {name: MODE, valueFrom: {configMapKeyRef: {name: app, key: mode}}}
        envFrom: [{secretRef: {name: more}}]
      volumes:
      - {name: tls, secret: {secretName: tls, items: [{key: tls.crt, path: a}]}}
      - {name: data, persistentVolumeClaim: {claimName: data}}
`

// Secrets are often made by Vault or by hand and are not in the repository. The good config
// works in real life, so whatever it refers to must exist.
func TestThingsMissingInTheGoodConfigAreMadeUp(t *testing.T) {
	good := parse(t, needsSecret+"---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: app}, data: {mode: fast}}")
	adapted, notes := New(good, Options{Knows: builtIn}).Adapt(good)

	db, ok := adapted.Get(manifest.Key{Kind: "Secret", Namespace: "default", Name: "db"})
	if !ok || db.Body["stringData"].(map[string]any)["password"] == "" {
		t.Errorf("Secret db = %v", db.Body)
	}
	tls, ok := adapted.Get(manifest.Key{Kind: "Secret", Namespace: "default", Name: "tls"})
	if !ok || tls.Body["stringData"].(map[string]any)["tls.crt"] == "" {
		t.Errorf("Secret tls = %v", tls.Body)
	}
	for _, key := range []manifest.Key{
		{Kind: "Secret", Namespace: "default", Name: "more"},
		{Kind: "ServiceAccount", Namespace: "default", Name: "web"},
		{Kind: "PersistentVolumeClaim", Namespace: "default", Name: "data"},
	} {
		if _, ok := adapted.Get(key); !ok {
			t.Errorf("%s was not made up", key)
		}
	}
	if _, ok := adapted.Get(manifest.Key{Kind: "Secret", Namespace: "default", Name: "extra"}); ok {
		t.Error("an optional secret was made up")
	}
	if !slices.ContainsFunc(notes, func(n string) bool {
		return strings.Contains(n, "Secret/db") && strings.Contains(n, "not in your files")
	}) {
		t.Errorf("notes = %q", notes)
	}
}

// When the good config brings all its Secrets, one that is missing in the bad config is a
// real suspect and must stay missing.
func TestNothingIsMadeUpWhenTheGoodConfigIsComplete(t *testing.T) {
	good := parse(t, needsSecret+`
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: app}, data: {mode: fast}}
---
{apiVersion: v1, kind: Secret, metadata: {name: db}, stringData: {password: x}}
---
{apiVersion: v1, kind: Secret, metadata: {name: more}}
---
{apiVersion: v1, kind: Secret, metadata: {name: tls}, stringData: {tls.crt: x}}
---
{apiVersion: v1, kind: ServiceAccount, metadata: {name: web}}
---
{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: data}}
`)
	bad := parse(t, strings.ReplaceAll(needsSecret, "name: db,", "name: db-prod,"))
	adapted, _ := New(good, Options{Knows: builtIn}).Adapt(bad)
	if len(adapted.Objects) != 1 {
		t.Errorf("made up %d objects", len(adapted.Objects)-1)
	}
}

// A Secret that is in the files but lacks a key is exactly the kind of mistake to find.
func TestMissingKeysInGivenSecretsStayMissing(t *testing.T) {
	good := parse(t, needsSecret+"---\n{apiVersion: v1, kind: Secret, metadata: {name: db}, stringData: {user: x}}")
	adapted, _ := New(good, Options{Knows: builtIn}).Adapt(good)
	db, _ := adapted.Get(manifest.Key{Kind: "Secret", Namespace: "default", Name: "db"})
	if _, there := db.Body["stringData"].(map[string]any)["password"]; there {
		t.Error("a key was added to a Secret from the files")
	}
}

func TestOutsideNetworkKeepsHostNetwork(t *testing.T) {
	text := `{apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {hostNetwork: true, containers: [{name: a, image: a, imagePullPolicy: Never}]}}`
	set := parse(t, text)
	adapted, _ := New(set, Options{Knows: builtIn, AllowEgress: true}).Adapt(set)
	wantYAML(t, adapted, text)
}
