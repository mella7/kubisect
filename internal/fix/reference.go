package fix

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/verdict"
)

var (
	missingKey    = regexp.MustCompile(`couldn't find key (\S+) in (Secret|ConfigMap) (?:\S+/)?(\S+)`)
	missingObject = regexp.MustCompile(`(?i)\b(secret|configmap) "([^"]+)" not found`)
)

// closestName answers a reference to something that does not exist with the name that was
// probably meant.
func closestName(c Case) []Candidate {
	if c.Symptom.Class != verdict.Config && c.Symptom.Class != verdict.Volume {
		return nil
	}
	if m := missingKey.FindStringSubmatch(c.Symptom.Message); m != nil {
		key, kind, name := m[1], m[2], m[3]
		if meant := closest(key, c.keys(kind, name)); meant != "" {
			return []Candidate{{
				Title:  fmt.Sprintf("Use the key %s of %s/%s, there is no %s", meant, kind, name, key),
				Config: c.refer(kind, name, key, name, meant),
			}}
		}
		return nil
	}
	if m := missingObject.FindStringSubmatch(c.Symptom.Message); m != nil {
		kind, name := "Secret", m[2]
		if strings.EqualFold(m[1], "configmap") {
			kind = "ConfigMap"
		}
		var names []string
		for _, o := range c.Bad.Objects {
			if o.Key.Kind == kind {
				names = append(names, o.Key.Name)
			}
		}
		if meant := closest(name, names); meant != "" {
			return []Candidate{{
				Title:  fmt.Sprintf("Use %s/%s, there is no %s/%s", kind, meant, kind, name),
				Config: c.refer(kind, name, "", meant, ""),
			}}
		}
	}
	return nil
}

// keys lists what is in a Secret or a ConfigMap.
func (c Case) keys(kind, name string) []string {
	var keys []string
	for _, o := range c.Bad.Objects {
		if o.Key.Kind != kind || o.Key.Name != name {
			continue
		}
		for _, field := range []string{"data", "stringData", "binaryData"} {
			for key := range manifest.Map(o.Body, field) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

var noFile = regexp.MustCompile(`(?i)no such file|cannot find the file|file not found|\bENOENT\b`)

// otherFile does the same for a file that comes from a ConfigMap or a Secret, when the config
// tells the program which one to read.
func otherFile(c Case) []Candidate {
	for _, line := range slices.Backward(c.Symptom.Log) {
		if !noFile.MatchString(line) {
			continue
		}
		for _, match := range anyPath.FindAllStringSubmatch(line, -1) {
			folder, name := path.Split(path.Clean(match[1]))
			source, files := c.mounted(path.Clean(folder))
			meant := closest(name, files)
			if meant == "" || meant == name {
				continue
			}
			found := false
			correct := func(text any) any {
				was, _ := text.(string)
				if !strings.Contains(was, name) {
					return text
				}
				found = true
				return strings.ReplaceAll(was, name, meant)
			}
			config := c.edit(func(_, container map[string]any) {
				for _, env := range manifest.Maps(container, "env") {
					if env["value"] != nil {
						env["value"] = correct(env["value"])
					}
				}
				for _, field := range []string{"command", "args"} {
					for i, word := range list(container, field) {
						list(container, field)[i] = correct(word)
					}
				}
			})
			if found {
				return []Candidate{{
					Title:  fmt.Sprintf("Use the file %s of %s, there is no %s", meant, source, name),
					Config: config,
				}}
			}
		}
	}
	return nil
}

// mounted finds the ConfigMap or Secret behind a folder, and the files that are in there.
func (c Case) mounted(folder string) (source string, files []string) {
	c.edit(func(pod, container map[string]any) {
		for _, mount := range manifest.Maps(container, "volumeMounts") {
			if path.Clean(manifest.Text(mount, "mountPath")) != folder || mount["subPath"] != nil {
				continue
			}
			for _, volume := range manifest.Maps(pod, "volumes") {
				if volume["name"] != mount["name"] {
					continue
				}
				for _, from := range []struct{ kind, field, name string }{{"ConfigMap", "configMap", "name"}, {"Secret", "secret", "secretName"}} {
					name := manifest.Text(volume, from.field, from.name)
					if name == "" {
						continue
					}
					source, files = from.kind+"/"+name, c.keys(from.kind, name)
					if items := manifest.Maps(volume, from.field, "items"); len(items) > 0 {
						files = nil
						for _, item := range items {
							files = append(files, manifest.Text(item, "path"))
						}
					}
				}
			}
		}
	})
	return source, files
}

// refer changes references to a Secret or a ConfigMap, or to one key in it when key is set.
func (c Case) refer(kind, name, key, newName, newKey string) *manifest.Set {
	field, volumeField, volumeName := "secretKeyRef", "secret", "secretName"
	from := "secretRef"
	if kind == "ConfigMap" {
		field, volumeField, volumeName, from = "configMapKeyRef", "configMap", "name", "configMapRef"
	}
	return c.edit(func(pod, container map[string]any) {
		for _, env := range manifest.Maps(container, "env") {
			ref := manifest.Map(env, "valueFrom", field)
			if ref["name"] == name && (key == "" || ref["key"] == key) {
				ref["name"] = newName
				if key != "" {
					ref["key"] = newKey
				}
			}
		}
		for _, env := range manifest.Maps(container, "envFrom") {
			if ref := manifest.Map(env, from); key == "" && ref["name"] == name {
				ref["name"] = newName
			}
		}
		for _, volume := range manifest.Maps(pod, "volumes") {
			source := manifest.Map(volume, volumeField)
			if source == nil || source[volumeName] != name {
				continue
			}
			source[volumeName] = newName
			for _, item := range manifest.Maps(source, "items") {
				if key != "" && item["key"] == key {
					item["key"] = newKey
				}
			}
		}
	})
}

// closest returns the option that is most like the name, or "" when none is.
func closest(name string, options []string) string {
	best, bestScore := "", 0.41 // more than 40 percent different is another name
	slices.Sort(options)
	for _, option := range options {
		score := float64(distance(name, option)) / float64(max(len(name), len(option)))
		if strings.Contains(name, option) || strings.Contains(option, name) {
			score /= 4
		}
		if score < bestScore {
			best, bestScore = option, score
		}
	}
	return best
}

// distance counts the letters that have to change to get from a to b.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}
			diagonal, row[j+1] = row[j+1], min(row[j+1]+1, row[j]+1, diagonal+cost)
		}
	}
	return row[len(b)]
}
