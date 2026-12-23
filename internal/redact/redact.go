// Package redact keeps secrets out of everything kubisect prints.
//
// The values are learned from the manifests, and then replaced wherever they show up: in
// diffs, in Kubernetes' messages and in the logs of the app.
package redact

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/manifest"
)

// shortest is the length from which a value is looked for in texts. Hiding every "1" or "true"
// would make logs unreadable and give the value away.
const shortest = 6

// secretFields hold the values of a Secret.
var secretFields = []string{"data", "stringData", "binaryData"}

var (
	secretName = regexp.MustCompile(`(?i)passw|passphrase|pwd|secret|token|credential|api_?key|access_?key|private_?key|signing_?key|encryption_?key|_dsn$`)
	// spelledOut finds secrets that are not in the manifests by what is around them, as in
	// scheme://user:password@host and --api-key=value.
	spelledOut = []*regexp.Regexp{
		regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s/:@]*:)([^\s/@]+)(@)`),
		regexp.MustCompile(`((?i:passw(?:or)?d|passphrase|secret|token|api[_-]?key)=)([^\s"',;&]+)()`),
	}
)

// Sensitive tells whether a variable with this name holds a secret.
func Sensitive(name string) bool { return secretName.MatchString(name) }

// Redactor hides the secrets of some configs.
type Redactor struct {
	salt     []byte
	replacer *strings.Replacer
}

// New learns the secrets in these configs.
func New(configs ...*manifest.Set) *Redactor {
	r := &Redactor{salt: make([]byte, 16)}
	_, _ = rand.Read(r.salt)   // never fails
	names := map[string]bool{} // these are no secrets, even when a Secret repeats one
	for _, config := range configs {
		for _, o := range config.Objects {
			names[o.Key.Name], names[o.Key.Namespace] = true, true
		}
	}
	var values []string
	learn := func(value string) {
		for _, line := range append(strings.Split(value, "\n"), value) {
			line = strings.TrimSpace(line)
			if len(line) >= shortest && !names[line] && !strings.HasPrefix(line, "-----") {
				values = append(values, line, base64.StdEncoding.EncodeToString([]byte(line)))
			}
		}
	}
	for _, config := range configs {
		for _, o := range config.Objects {
			if o.Key.Kind == "Secret" {
				for _, field := range secretFields {
					for name := range manifest.Map(o.Body, field) {
						learn(manifest.Text(o.Body, field, name))
					}
				}
			}
			for _, container := range manifest.Containers(o.PodSpec()) {
				for _, env := range manifest.Maps(container, "env") {
					if Sensitive(manifest.Text(env, "name")) {
						learn(manifest.Text(env, "value"))
					}
				}
			}
		}
	}
	// Longer ones first, because one secret can be part of another.
	slices.SortFunc(values, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	var pairs []string
	for _, value := range slices.Compact(values) {
		pairs = append(pairs, value, r.tag(value))
	}
	r.replacer = strings.NewReplacer(pairs...)
	return r
}

// tag stands for a value. Equal values get equal tags, so that a change can still be seen. The
// salt is different in every run, which makes it useless to try values until the tag fits.
func (r *Redactor) tag(value string) string {
	sum := sha256.Sum256(append(slices.Clone(r.salt), value...))
	return "hidden-" + hex.EncodeToString(sum[:3])
}

// Text hides secrets in a message, a log line or a file.
func (r *Redactor) Text(text string) string {
	text = r.replacer.Replace(text)
	for _, pattern := range spelledOut {
		text = pattern.ReplaceAllStringFunc(text, func(found string) string {
			parts := pattern.FindStringSubmatch(found)
			if strings.HasPrefix(parts[2], "hidden-") {
				return found
			}
			return parts[1] + r.tag(parts[2]) + parts[3]
		})
	}
	return text
}

// Object returns a copy that can be shown.
func (r *Redactor) Object(o manifest.Object) manifest.Object {
	if o.Body == nil {
		return o
	}
	shown := manifest.Object{Key: o.Key, Body: r.walk(o.Body, false).(map[string]any)}
	for field, values := range o.Body {
		if o.Key.Kind == "Secret" && slices.Contains(secretFields, field) {
			shown.Body[field] = r.walk(values, true)
		}
	}
	return shown
}

// Change returns both values of a change so that they can be shown.
func (r *Redactor) Change(c delta.Change) (before, after any) {
	show := func(value any) any {
		if whole, ok := value.(map[string]any); ok && len(c.Path) == 0 {
			return r.Object(manifest.Object{Key: c.Object, Body: whole}).Body
		}
		inSecret := c.Object.Kind == "Secret" && slices.ContainsFunc(secretFields, c.Path.Has)
		return r.walk(value, inSecret || c.Path.EndsWith("value") && Sensitive(c.Path.Item("env")))
	}
	return show(c.Old), show(c.New)
}

// walk copies a tree without its secrets. all is set where everything is one.
func (r *Redactor) walk(node any, all bool) any {
	switch node := node.(type) {
	case map[string]any:
		clean := make(map[string]any, len(node))
		name, _ := node["name"].(string)
		for field, value := range node {
			clean[field] = r.walk(value, all || field == "value" && Sensitive(name))
		}
		return clean
	case []any:
		clean := make([]any, len(node))
		for i, value := range node {
			clean[i] = r.walk(value, all)
		}
		return clean
	case string:
		if all {
			return r.tag(node)
		}
		return r.Text(node)
	}
	return node
}
