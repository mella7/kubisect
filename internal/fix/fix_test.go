package fix

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	manifest.Clean(set)
	manifest.Align(set, set)
	return set
}

// newCase builds a case in which every difference between the two configs is the cause.
func newCase(t *testing.T, good, bad string, symptom verdict.Failure) Case {
	t.Helper()
	g, b := parse(t, good), parse(t, bad)
	comparison := delta.Compare(g, b)
	return Case{
		Bad:     b,
		Cause:   comparison.Changes(),
		Symptom: symptom,
		Without: func(id string) *manifest.Set {
			var rest []string
			for _, c := range comparison.Changes() {
				if c.ID != id {
					rest = append(rest, c.ID)
				}
			}
			return comparison.With(rest...)
		},
	}
}

func deployment(container string) string {
	return "{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {template: {metadata: {labels: {app: web, part: front}}, spec: {containers: [{name: web, image: web:1, " + container + "}]}}}}\n"
}

func failure(class verdict.Class, message string, log ...string) verdict.Failure {
	return verdict.Failure{Class: class, Workload: "Deployment/web", Container: "web", Message: message, Log: log}
}

// repairs returns the suggestions that do more than take the change back.
func repairs(c Case) []Candidate {
	return slices.DeleteFunc(Propose(c), func(k Candidate) bool { return k.Undo })
}

func only(t *testing.T, candidates []Candidate, title string) Candidate {
	t.Helper()
	if len(candidates) != 1 {
		var titles []string
		for _, c := range candidates {
			titles = append(titles, c.Title)
		}
		t.Fatalf("suggestions = %q, want one", titles)
	}
	if candidates[0].Title != title {
		t.Errorf("title = %q, want %q", candidates[0].Title, title)
	}
	return candidates[0]
}

func container(t *testing.T, set *manifest.Set) map[string]any {
	t.Helper()
	for _, o := range set.Objects {
		if o.Key.Kind == "Deployment" {
			return manifest.Containers(o.PodSpec())[0]
		}
	}
	t.Fatal("no Deployment")
	return nil
}

func TestTakingTheChangeBackIsAlwaysSuggested(t *testing.T) {
	c := newCase(t, deployment("env: [{name: A, value: x}]"), deployment("env: [{name: A, value: z}]"), failure(verdict.Crash, ""))
	undo := only(t, Propose(c), "Set containers[web].env[A].value back to x")
	if !undo.Undo {
		t.Error("it is not marked as undo")
	}
	if got := manifest.Text(manifest.Maps(container(t, undo.Config), "env")[0], "value"); got != "x" {
		t.Errorf("value = %q", got)
	}
}

func TestEveryChangeOfACauseCanBeTakenBackAlone(t *testing.T) {
	c := newCase(t,
		deployment("args: [a], resources: {limits: {memory: 1Gi}}"),
		deployment("args: [a], resources: {limits: {memory: 1Mi}}, command: [x]"), failure(verdict.Crash, ""))
	var titles []string
	for _, k := range Propose(c) {
		titles = append(titles, k.Title)
	}
	want := []string{"Remove containers[web].command", "Set containers[web].resources.limits.memory back to 1Gi"}
	if !slices.Equal(titles, want) {
		t.Errorf("titles = %q, want %q", titles, want)
	}
}

func TestReadOnlyFilesystemGetsAWritableFolder(t *testing.T) {
	good, bad := deployment(""), deployment("securityContext: {readOnlyRootFilesystem: true}")
	for line, folder := range map[string]string{
		"OSError: [Errno 30] Read-only file system: '/tmp/cache.db'":                                                 "/tmp",
		"open /var/log/app/today.log: read-only file system":                                                         "/var/log/app",
		"Error: EROFS: read-only file system, open '/home/node/.npm/x.json'":                                         "/home/node/.npm",
		"sh: can't create /data/out.txt: Read-only file system":                                                      "/data",
		`2026/12/22 20:15:01 [emerg] 1#1: mkdir() "/var/cache/nginx/client_temp" failed (30: Read-only file system)`: "/var/cache/nginx",
		"mkdir: can't create directory '/app/uploads': Read-only file system":                                        "/app/uploads",
		"mkdir: cannot create directory '/cache': Read-only file system":                                             "/cache",
		// The name is different every time.
		"java.io.FileNotFoundException: /tmp/tomcat.8080.5312/work/x (Read-only file system)": "/tmp",
		// An empty volume over all of /var would hide what the image has there.
		"mkdir: can't create directory '/var/spool': Read-only file system": "/var/spool",
	} {
		candidate := only(t, repairs(newCase(t, good, bad, failure(verdict.Crash, "", "starting", line))),
			"Keep the filesystem read-only, but make "+folder+" writable")
		web := container(t, candidate.Config)
		mounts := manifest.Maps(web, "volumeMounts")
		if len(mounts) != 1 || mounts[0]["mountPath"] != folder {
			t.Errorf("%s: mounts = %v", line, mounts)
		}
		if manifest.At(web, "securityContext", "readOnlyRootFilesystem") != true {
			t.Errorf("%s: the filesystem is no longer read-only", line)
		}
	}
}

// The file sits next to the program. No volume can make only that writable, so there is
// nothing to suggest.
func TestNoVolumeGoesOverTheProgram(t *testing.T) {
	for _, line := range []string{"open /app/app.log: read-only file system", "open /etc/hosts: read-only file system"} {
		c := newCase(t, deployment(""), deployment("securityContext: {readOnlyRootFilesystem: true}"), failure(verdict.Crash, "", line))
		if all := repairs(c); len(all) > 0 {
			t.Errorf("%s: suggested %q", line, all[0].Title)
		}
	}
}

// Programs report one missing folder at a time.
func TestWritableFoldersAreAddedUntilItWorks(t *testing.T) {
	c := newCase(t, deployment(""), deployment("securityContext: {readOnlyRootFilesystem: true}"),
		failure(verdict.Crash, "", `mkdir() "/var/cache/nginx/client_temp" failed (30: Read-only file system)`))
	candidate := repairs(c)[0]
	better := candidate.Improve(failure(verdict.Crash, "", `open() "/run/nginx.pid" failed (30: Read-only file system)`))
	if better == nil {
		t.Fatal("no second try")
	}
	if want := "Keep the filesystem read-only, but make /var/cache/nginx and /run writable"; better.Title != want {
		t.Errorf("title = %q, want %q", better.Title, want)
	}
	if n := len(manifest.Maps(container(t, better.Config), "volumeMounts")); n != 2 {
		t.Errorf("%d mounts, want 2", n)
	}
	if better.Improve(failure(verdict.Crash, "", `open() "/run/nginx.pid" failed (30: Read-only file system)`)) != nil {
		t.Error("the same folder is tried again")
	}
	if better.Improve(failure(verdict.OutOfMemory, "")) != nil {
		t.Error("a different problem is answered with one more folder")
	}
}

func TestMemoryLimitIsRaisedStepByStep(t *testing.T) {
	c := newCase(t, deployment("resources: {limits: {memory: 512Mi}}"), deployment("resources: {limits: {memory: 32Mi}}"), failure(verdict.OutOfMemory, ""))
	candidate := only(t, repairs(c), "Raise the memory limit of web from 32Mi to 64Mi")
	better := candidate.Improve(failure(verdict.OutOfMemory, ""))
	if better == nil || better.Title != "Raise the memory limit of web from 32Mi to 128Mi" {
		t.Fatalf("second try = %+v", better)
	}
	if got := manifest.Text(container(t, better.Config), "resources", "limits", "memory"); got != "128Mi" {
		t.Errorf("limit = %s", got)
	}
	if better.Improve(failure(verdict.Crash, "")) != nil {
		t.Error("a crash is answered with more memory")
	}
}

func TestProbeIsPointedAtAPortThatIsOpen(t *testing.T) {
	c := newCase(t,
		deployment("ports: [{containerPort: 8080}], readinessProbe: {httpGet: {path: /, port: 8080}}"),
		deployment("ports: [{containerPort: 8080}], readinessProbe: {httpGet: {path: /, port: 80}}"),
		failure(verdict.Readiness, "Readiness probe failed: dial tcp 10.1.1.1:80: connect: connection refused"))
	candidate := only(t, repairs(c), "Let the readinessProbe of web ask port 8080, which the container opens")
	if got := manifest.At(container(t, candidate.Config), "readinessProbe", "httpGet", "port"); got != int64(8080) {
		t.Errorf("port = %v", got)
	}
}

func TestSlowStartGetsAStartupProbe(t *testing.T) {
	c := newCase(t,
		deployment("livenessProbe: {httpGet: {path: /, port: 80}, initialDelaySeconds: 60}"),
		deployment("livenessProbe: {httpGet: {path: /, port: 80}, initialDelaySeconds: 1}"),
		failure(verdict.Liveness, "Liveness probe failed: connection refused"))
	candidate := only(t, repairs(c), "Give web up to a minute to start with a startupProbe")
	probe := manifest.Map(container(t, candidate.Config), "startupProbe")
	if manifest.Text(probe, "httpGet", "path") != "/" || probe["failureThreshold"] != int64(30) || probe["periodSeconds"] != int64(2) {
		t.Errorf("startupProbe = %v", probe)
	}
}

const secret = "---\n{apiVersion: v1, kind: Secret, metadata: {name: db}, stringData: {password: x, user: y}}\n"

func env(name, key string) string {
	return "env: [{name: PASSWORD, valueFrom: {secretKeyRef: {name: " + name + ", key: " + key + "}}}]"
}

func TestMissingKeyIsReplacedByTheClosestOne(t *testing.T) {
	c := newCase(t, deployment(env("db", "password"))+secret, deployment(env("db", "db_password"))+secret,
		failure(verdict.Config, "couldn't find key db_password in Secret default/db"))
	candidate := only(t, repairs(c), "Use the key password of Secret/db, there is no db_password")
	if got := manifest.Text(manifest.Maps(container(t, candidate.Config), "env")[0], "valueFrom", "secretKeyRef", "key"); got != "password" {
		t.Errorf("key = %s", got)
	}
}

func TestMissingSecretIsReplacedByTheClosestOne(t *testing.T) {
	c := newCase(t, deployment(env("db", "password"))+secret, deployment(env("db-prod", "password"))+secret,
		failure(verdict.Config, `secret "db-prod" not found`))
	candidate := only(t, repairs(c), "Use Secret/db, there is no Secret/db-prod")
	if got := manifest.Text(manifest.Maps(container(t, candidate.Config), "env")[0], "valueFrom", "secretKeyRef", "name"); got != "db" {
		t.Errorf("name = %s", got)
	}
}

func TestNothingIsGuessedWhenNoNameIsClose(t *testing.T) {
	c := newCase(t, deployment(env("db", "password"))+secret, deployment(env("mail", "password"))+secret,
		failure(verdict.Config, `secret "mail" not found`))
	if got := repairs(c); len(got) > 0 {
		t.Errorf("suggests %q", got[0].Title)
	}
}

// Taking the old name back would make it work as well, and quietly skip what is new.
func TestMissingFileIsReplacedByTheClosestOne(t *testing.T) {
	mounted := func(container string) string {
		pod := strings.Replace(deployment(container+", volumeMounts: [{name: sql, mountPath: /sql}]"), "containers:", "volumes: [{name: sql, configMap: {name: sql}}], containers:", 1)
		return pod + "---\n{apiVersion: v1, kind: ConfigMap, metadata: {name: sql}, data: {1-users.sql: a, 2-orders.sql: b}}\n"
	}
	for _, line := range []string{
		"cat: can't open '/sql/2_orders.sql': No such file or directory",
		"panic: open /sql/2_orders.sql: no such file or directory",
		"Error: ENOENT: no such file or directory, open '/sql/2_orders.sql'",
	} {
		for bad, want := range map[string]string{
			"env: [{name: FILE, value: 2_orders.sql}]":   "env: [{name: FILE, value: 2-orders.sql}]",
			"args: [--file=/sql/2_orders.sql, up]":       "args: [--file=/sql/2-orders.sql, up]",
			"command: [sh, -c, 'cat /sql/2_orders.sql']": "command: [sh, -c, 'cat /sql/2-orders.sql']",
		} {
			c := newCase(t, mounted("tty: true"), mounted(bad), failure(verdict.Crash, "", line, "exiting"))
			candidate := only(t, repairs(c), "Use the file 2-orders.sql of ConfigMap/sql, there is no 2_orders.sql")
			if got := candidate.Config.YAML(); got != parse(t, mounted(want)).YAML() {
				t.Errorf("config:\n%s", got)
			}
		}
	}
	for _, line := range []string{
		"open /etc/2_orders.sql: no such file or directory", // no volume there
		"open /sql/settings.json: no such file or directory",
		"read /sql/2_orders.sql: input/output error",
	} {
		c := newCase(t, mounted("tty: true"), mounted("env: [{name: FILE, value: 2_orders.sql}]"), failure(verdict.Crash, "", line))
		if all := repairs(c); len(all) > 0 {
			t.Errorf("%s: suggested %q", line, all[0].Title)
		}
	}
	// The name is in the program itself. Nothing in the config can be corrected.
	c := newCase(t, mounted("tty: true"), mounted("args: [up]"), failure(verdict.Crash, "", "open /sql/2_orders.sql: no such file or directory"))
	if all := repairs(c); len(all) > 0 {
		t.Errorf("suggested %q", all[0].Title)
	}
}

func TestMissingFileInASecretWithChosenKeys(t *testing.T) {
	mounted := func(file string) string {
		pod := strings.Replace(deployment("args: ["+file+"], volumeMounts: [{name: tls, mountPath: /tls/}]"), "containers:",
			"volumes: [{name: tls, secret: {secretName: tls, items: [{key: a, path: server.crt}]}}], containers:", 1)
		return pod + "---\n{apiVersion: v1, kind: Secret, metadata: {name: tls}, stringData: {a: x, server.cert: old}}\n"
	}
	c := newCase(t, mounted("/tls/server.crt"), mounted("/tls/server.cert"), failure(verdict.Crash, "", "open /tls/server.cert: no such file or directory"))
	candidate := only(t, repairs(c), "Use the file server.crt of Secret/tls, there is no server.cert")
	if got := list(container(t, candidate.Config), "args")[0]; got != "/tls/server.crt" {
		t.Errorf("args = %v", got)
	}
}

func rbac(verbs string) string {
	return `---
{apiVersion: rbac.authorization.k8s.io/v1, kind: Role, metadata: {name: reader}, rules: [{apiGroups: [""], resources: [pods], verbs: [` + verbs + `]}]}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: web}, roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: reader}, subjects: [{kind: ServiceAccount, name: web, namespace: default}]}
`
}

func denied(verb, resource string) string {
	return `Error from server (Forbidden): ` + resource + ` is forbidden: User "system:serviceaccount:default:web" cannot ` + verb + ` resource "` + resource + `" in API group "" in the namespace "default"`
}

func TestExactlyTheMissingPermissionIsGranted(t *testing.T) {
	c := newCase(t, deployment("args: [a]")+rbac("get, list, watch, delete"), deployment("args: [a]")+rbac("get"), failure(verdict.Crash, "", denied("list", "pods")))
	candidate := only(t, repairs(c), "Allow ServiceAccount web to list pods")
	better := candidate.Improve(failure(verdict.Crash, "", denied("watch", "pods")))
	if better == nil || better.Title != "Allow ServiceAccount web to list and watch pods" {
		t.Fatalf("second try = %+v", better)
	}
	role, _ := better.Config.Get(manifest.Key{Group: "rbac.authorization.k8s.io", Kind: "Role", Namespace: "default", Name: "reader"})
	want := parse(t, strings.Split(rbac("get, list, watch"), "---")[1]).Objects[0]
	if role.YAML() != want.YAML() {
		t.Errorf("role:\n%s\nwant:\n%s", role.YAML(), want.YAML())
	}
}

func TestARoleIsMadeWhenThereIsNone(t *testing.T) {
	c := newCase(t, deployment("args: [a]")+rbac("get"), deployment("args: [a]"), failure(verdict.Crash, "", denied("get", "configmaps")))
	candidate := only(t, repairs(c), "Allow ServiceAccount web to get configmaps")
	want := parse(t, `
{apiVersion: rbac.authorization.k8s.io/v1, kind: Role, metadata: {name: web-configmaps}, rules: [{apiGroups: [""], resources: [configmaps], verbs: [get]}]}
---
{apiVersion: rbac.authorization.k8s.io/v1, kind: RoleBinding, metadata: {name: web-configmaps}, roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: web-configmaps}, subjects: [{kind: ServiceAccount, name: web, namespace: default}]}
`)
	for _, o := range want.Objects {
		made, ok := candidate.Config.Get(o.Key)
		if !ok || made.YAML() != o.YAML() {
			t.Errorf("%s:\n%s\nwant:\n%s", o.Key, made.YAML(), o.YAML())
		}
	}
}

func TestImageThatRunsAsRootGetsAUser(t *testing.T) {
	c := newCase(t, deployment(""), deployment("securityContext: {runAsNonRoot: true}"),
		failure(verdict.Start, "container has runAsNonRoot and image will run as root"))
	candidate := only(t, repairs(c), "Run web as user 10001 instead of root")
	if got := manifest.At(container(t, candidate.Config), "securityContext", "runAsUser"); got != int64(10001) {
		t.Errorf("user = %v", got)
	}
}

func TestPodSecurityGetsWhatItAsksFor(t *testing.T) {
	namespace := "---\n{apiVersion: v1, kind: Namespace, metadata: {name: default, labels: {pod-security.kubernetes.io/enforce: restricted}}}\n"
	c := newCase(t, deployment(""), deployment("")+namespace, verdict.Failure{Class: verdict.Blocked, Workload: "Deployment/web", Message: `pods "web-1" is forbidden: violates PodSecurity "restricted:latest": allowPrivilegeEscalation != false (container "web" must set securityContext.allowPrivilegeEscalation=false), unrestricted capabilities (container "web" must set securityContext.capabilities.drop=["ALL"]), runAsNonRoot != true (pod or container "web" must set securityContext.runAsNonRoot=true), seccompProfile (pod or container "web" must set securityContext.seccompProfile.type to "RuntimeDefault" or "Localhost")`})
	candidate := only(t, repairs(c), "Give the pods of Deployment/web the security settings that the namespace requires")
	want := parse(t, deployment(`securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}, runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}`))
	if got := candidate.Config.Objects[0].YAML(); got != want.Objects[0].YAML() {
		t.Errorf("deployment:\n%s\nwant:\n%s", got, want.Objects[0].YAML())
	}
	better := candidate.Improve(failure(verdict.Start, "container has runAsNonRoot and image will run as root"))
	if better == nil || manifest.At(container(t, better.Config), "securityContext", "runAsUser") != int64(10001) {
		t.Errorf("second try = %+v", better)
	}
}

func service(selector, target string) string {
	return "---\n{apiVersion: v1, kind: Service, metadata: {name: web}, spec: {selector: {" + selector + "}, ports: [{port: 80, targetPort: " + target + "}]}}\n"
}

func TestServiceIsPointedAtItsPods(t *testing.T) {
	ports := "ports: [{containerPort: 8080}]"
	c := newCase(t, deployment(ports)+service("app: web", "8080"), deployment(ports)+service("app: wbe", "8080"),
		verdict.Failure{Class: verdict.Unreachable, Workload: "Service/web", Message: "no ready pod matches its selector app=wbe"})
	candidate := only(t, repairs(c), "Point Service/web at the pods of Deployment/web")
	if got := manifest.Text(candidate.Config.Objects[1].Body, "spec", "selector", "app"); got != "web" {
		t.Errorf("selector = %q", got)
	}

	c = newCase(t, deployment(ports)+service("app: web", "8080"), deployment(ports)+service("app: web", "81"),
		verdict.Failure{Class: verdict.Unreachable, Workload: "Service/web", Message: "port 80 goes to port 81 of the pod, and nothing listens there"})
	candidate = only(t, repairs(c), "Send Service/web to port 8080, which web opens")
	if got := manifest.At(manifest.Maps(candidate.Config.Objects[1].Body, "spec", "ports")[0], "targetPort"); got != int64(8080) {
		t.Errorf("target = %v", got)
	}
}

func TestSuggestionsDoNotTouchTheBadConfig(t *testing.T) {
	c := newCase(t, deployment(""), deployment("securityContext: {readOnlyRootFilesystem: true}"),
		failure(verdict.Crash, "", "OSError: Read-only file system: '/tmp/x'"))
	before := c.Bad.Objects[0].YAML()
	Propose(c)
	if after := c.Bad.Objects[0].YAML(); after != before {
		t.Errorf("the bad config was changed:\n%s", after)
	}
}

// Working comes first, then security, then how small the change is.
func TestRanking(t *testing.T) {
	broken := &verdict.Failure{Class: verdict.Crash}
	all := []Tried{
		{Candidate: Candidate{Title: "refused"}, Refused: errors.New("privileged")},
		{Candidate: Candidate{Title: "fails"}, Failure: broken},
		{Candidate: Candidate{Title: "undo, weaker", Undo: true}, Works: true, Weaker: []string{"x"}, Lines: 1},
		{Candidate: Candidate{Title: "repair, long"}, Works: true, Lines: 9},
		{Candidate: Candidate{Title: "repair, short"}, Works: true, Lines: 5},
	}
	Rank(all)
	var titles []string
	for _, k := range all {
		titles = append(titles, k.Title)
	}
	want := []string{"repair, short", "repair, long", "undo, weaker", "fails", "refused"}
	if !slices.Equal(titles, want) {
		t.Errorf("order = %q, want %q", titles, want)
	}
}

// "Deny everything" also denies DNS, and then every host name fails.
func TestNetworkPolicyLetsDNSThrough(t *testing.T) {
	policy := "---\n{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny}, spec: {podSelector: {}, policyTypes: [Egress], egress: [{to: [{podSelector: {}}]}]}}\n"
	c := newCase(t, deployment(""), deployment("")+policy, failure(verdict.Crash, "", "wget: bad address 'db'"))
	candidate := only(t, repairs(c), "Let the pods behind NetworkPolicy/deny reach the cluster's DNS")
	want := parse(t, `{apiVersion: networking.k8s.io/v1, kind: NetworkPolicy, metadata: {name: deny}, spec: {podSelector: {}, policyTypes: [Egress], egress: [
{to: [{podSelector: {}}]},
{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}}], ports: [{port: 53, protocol: UDP}, {port: 53, protocol: TCP}]}]}}`)
	if got := candidate.Config.Objects[1].YAML(); got != want.Objects[0].YAML() {
		t.Errorf("policy:\n%s\nwant:\n%s", got, want.Objects[0].YAML())
	}
}

func TestTitlesDoNotGiveSecretsAway(t *testing.T) {
	c := newCase(t, deployment("env: [{name: DB_PASSWORD, value: abc}]"), deployment("env: [{name: DB_PASSWORD, value: abd}]"), failure(verdict.Crash, "", "login failed"))
	for _, candidate := range Propose(c) {
		if strings.Contains(candidate.Title, "abc") || strings.Contains(candidate.Title, "abd") {
			t.Errorf("title = %q", candidate.Title)
		}
	}
}

// Python looks for a folder it can write to, and says something else when there is none.
func TestNoTemporaryDirectory(t *testing.T) {
	c := newCase(t, deployment(""), deployment("securityContext: {readOnlyRootFilesystem: true}"),
		failure(verdict.Crash, "", "FileNotFoundError: [Errno 2] No usable temporary directory found in ['/tmp', '/var/tmp', '/usr/tmp', '/app']"))
	only(t, repairs(c), "Keep the filesystem read-only, but make /tmp writable")
}

// Every resolver has its own words for a name it cannot find.
func TestLostNamesAreRecognised(t *testing.T) {
	for _, line := range []string{
		"wget: bad address 'db'",
		"dial tcp: lookup db on 10.96.0.10:53: read udp 10.244.0.5:41873->10.96.0.10:53: i/o timeout",
		"dial tcp: lookup db: no such host",
		"cannot reach the api: <urlopen error [Errno -3] Try again>",
		"cannot reach the api: <urlopen error [Errno -3] Temporary failure in name resolution>",
		"<urlopen error [Errno -2] Name does not resolve>",
		"Error: getaddrinfo EAI_AGAIN db",
		"Error: getaddrinfo ENOTFOUND db",
		"curl: (6) Could not resolve host: db",
		"java.net.UnknownHostException: db",
	} {
		if !noName.MatchString(line) {
			t.Errorf("%q is not recognised", line)
		}
	}
	for _, line := range []string{"connection refused", "HTTP 503, try again later", "dial tcp 10.0.0.1:5432: i/o timeout"} {
		if noName.MatchString(line) {
			t.Errorf("%q is taken for a DNS problem", line)
		}
	}
}
