package redact

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
)

const key = `-----BEGIN PRIVATE KEY-----
MIIEvQIBADANBgkqhkiG9w0BAQEFAASC
BKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj
-----END PRIVATE KEY-----
`

func parse(t *testing.T, text string) *manifest.Set {
	t.Helper()
	set, err := manifest.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatal(err)
	}
	manifest.Clean(set)
	return set
}

func app(t *testing.T) *manifest.Set {
	return parse(t, `
apiVersion: v1
kind: Secret
metadata: {name: db}
data: {password: `+base64.StdEncoding.EncodeToString([]byte("correct-horse"))+`}
stringData: {pin: "1234", tls.key: "`+strings.ReplaceAll(key, "\n", `\n`)+`"}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  template:
    spec:
      containers:
      - name: web
        env:
        - {name: STRIPE_API_KEY, value: sk_live_51H8xyz}
        - {name: DATABASE_URL, value: "postgres://shop:s3cr3tpw@db:5432/shop"}
        - {name: LOG_LEVEL, value: warning}
        - {name: USE_TOKEN, value: "true"}
`)
}

func TestSecretsNeverGetThrough(t *testing.T) {
	r := New(app(t))
	for _, text := range []string{
		"password is correct-horse",
		"auth failed for shop with 'correct-horse'",
		"header: " + base64.StdEncoding.EncodeToString([]byte("correct-horse")),
		"using sk_live_51H8xyz",
		"cannot connect to postgres://shop:s3cr3tpw@db:5432/shop",
		"parse error near MIIEvQIBADANBgkqhkiG9w0BAQEFAASC",
		"dial mysql://root:other-password@db:3306", // not in the manifests, still a password
		"exec: server --port=80 --db-password=other-password --debug",
	} {
		got := r.Text(text)
		for _, secret := range []string{"correct-horse", "Y29ycmVjdC1ob3JzZQ", "sk_live", "s3cr3tpw", "MIIEvQ", "other-password"} {
			if strings.Contains(got, secret) {
				t.Errorf("%q became %q", text, got)
			}
		}
	}
}

func TestOrdinaryTextStays(t *testing.T) {
	r := New(app(t))
	for _, text := range []string{
		"warning: LOG_LEVEL is true", "exit code 1234", "listening on http://db:5432/shop",
		"see https://example.com/a:b@c", "-----BEGIN PRIVATE KEY-----",
	} {
		if got := r.Text(text); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
}

// A Secret often holds a host name, too. Hiding the name of a Service would ruin every log.
func TestNamesOfObjectsStay(t *testing.T) {
	r := New(parse(t, `
{apiVersion: v1, kind: Secret, metadata: {name: db, namespace: production}, stringData: {host: postgres, env: production, user: shopkeeper}}
---
{apiVersion: v1, kind: Service, metadata: {name: postgres, namespace: production}}`))
	text := "shopkeeper cannot connect to postgres in production"
	if got := r.Text(text); !strings.HasSuffix(got, " cannot connect to postgres in production") || strings.Contains(got, "shopkeeper") {
		t.Errorf("got %q", got)
	}
}

// In a Secret everything is secret, even a value that is too short to look for in logs.
func TestObjectsAreMaskedByStructure(t *testing.T) {
	set := app(t)
	r := New(set)
	masked := r.Object(set.Objects[0]).YAML()
	for _, secret := range []string{"1234", "correct-horse", "MIIEvQ", "BEGIN PRIVATE KEY"} {
		if strings.Contains(masked, secret) {
			t.Errorf("%q is still in\n%s", secret, masked)
		}
	}
	if !strings.Contains(masked, "password: hidden-") || !strings.Contains(masked, "name: db") {
		t.Errorf("masked secret:\n%s", masked)
	}
	if manifest.Text(set.Objects[0].Body, "stringData", "pin") != "1234" {
		t.Error("the original was changed")
	}
	manifest.Maps(manifest.Containers(set.Objects[1].PodSpec())[0], "env")[0]["value"] = "short"
	deployment := r.Object(set.Objects[1]).YAML()
	if strings.Contains(deployment, "sk_live") || strings.Contains(deployment, "short") || strings.Contains(deployment, "s3cr3tpw") || !strings.Contains(deployment, "value: warning") {
		t.Errorf("masked deployment:\n%s", deployment)
	}
}

// Whether a secret changed is the interesting part, what it is is not.
func TestChangedSecretsCanBeToldApart(t *testing.T) {
	good := parse(t, "{apiVersion: v1, kind: Secret, metadata: {name: db}, stringData: {a: one, b: same}}")
	bad := parse(t, "{apiVersion: v1, kind: Secret, metadata: {name: db}, stringData: {a: two, b: same}}")
	r := New(good, bad)
	before, after := r.Object(good.Objects[0]), r.Object(bad.Objects[0])
	if manifest.Text(before.Body, "stringData", "a") == manifest.Text(after.Body, "stringData", "a") {
		t.Error("a changed value looks the same")
	}
	if manifest.Text(before.Body, "stringData", "b") != manifest.Text(after.Body, "stringData", "b") {
		t.Error("the same value looks changed")
	}
	if New(good).Object(good.Objects[0]).YAML() == before.YAML() {
		t.Error("the tag depends on the value alone, so it can be looked up")
	}
}

func TestValuesOfChanges(t *testing.T) {
	good := parse(t, `
{apiVersion: v1, kind: Secret, metadata: {name: db, labels: {tier: one}}, stringData: {pin: "1234"}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: web}, data: {count: "3", a: correct-horse}}`)
	bad := parse(t, `
{apiVersion: v1, kind: Secret, metadata: {name: db, labels: {tier: two}}, stringData: {pin: "9876"}}
---
{apiVersion: v1, kind: ConfigMap, metadata: {name: web}, data: {count: "4", a: b}}
---
{apiVersion: v1, kind: Secret, metadata: {name: more}, stringData: {x: correct-horse, z: "77"}}`)
	env := func(value string) string {
		return "\n---\n{apiVersion: v1, kind: Pod, metadata: {name: web}, spec: {containers: [{name: web, env: [{name: DB_PASSWORD, value: " + value + "}, {name: MODE, value: " + value + "x}]}]}}"
	}
	good.Put(parse(t, env("abc")).Objects[0])
	bad.Put(parse(t, env("abd")).Objects[0])
	r := New(good, bad)
	shown := map[string]string{}
	for _, c := range delta.Compare(good, bad).Changes() {
		before, after := r.Change(c)
		shown[c.Object.String()+" "+c.Path.String()] = fmt.Sprint(before, " > ", after)
	}
	for change, want := range map[string]string{
		"Secret/db stringData.pin":                            `^hidden-\w+ > hidden-\w+$`,
		"Secret/db metadata.labels.tier":                      `^one > two$`,
		"ConfigMap/web data.count":                            `^3 > 4$`,
		"ConfigMap/web data.a":                                `^hidden-\w+ > b$`,
		"Pod/web spec.containers[web].env[DB_PASSWORD].value": `^hidden-\w+ > hidden-\w+$`,
		"Pod/web spec.containers[web].env[MODE].value":        `^abcx > abdx$`,
		"Secret/more ":                                        `^<nil> > map\[.*name:more.*x:hidden-\w+ z:hidden-\w+`,
	} {
		if !regexp.MustCompile(want).MatchString(shown[change]) {
			t.Errorf("%s is shown as %q, want %s", change, shown[change], want)
		}
	}
}
