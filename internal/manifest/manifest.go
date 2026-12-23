// Package manifest reads Kubernetes manifests into plain trees that are easy to compare.
package manifest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	utiljson "k8s.io/apimachinery/pkg/util/json"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// Key says which object this is. The API version is left out on purpose: a Deployment stays
// the same Deployment when one side writes apps/v1 and the other apps/v1beta2.
type Key struct {
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

func (k Key) String() string { return k.Kind + "/" + k.Name }

// Object is one Kubernetes resource. Numbers are int64 or float64, as client-go expects.
type Object struct {
	Key  Key
	Body map[string]any
}

// Set is one version of an app, with its objects in the order they were written.
type Set struct {
	Objects []Object
	// Notes tell the user what was left out while reading.
	Notes []string
}

// Get returns the object with this key.
func (s *Set) Get(key Key) (Object, bool) {
	if i := s.index(key); i >= 0 {
		return s.Objects[i], true
	}
	return Object{}, false
}

// Put adds an object, or replaces the one with the same key.
func (s *Set) Put(o Object) (replaced bool) {
	if i := s.index(o.Key); i >= 0 {
		s.Objects[i] = o
		return true
	}
	s.Objects = append(s.Objects, o)
	return false
}

func (s *Set) index(key Key) int {
	for i, o := range s.Objects {
		if o.Key == key {
			return i
		}
	}
	return -1
}

// Clone returns a deep copy.
func (s *Set) Clone() *Set {
	clone := &Set{Objects: make([]Object, len(s.Objects)), Notes: append([]string(nil), s.Notes...)}
	for i, o := range s.Objects {
		clone.Objects[i] = Object{Key: o.Key, Body: DeepCopy(o.Body).(map[string]any)}
	}
	return clone
}

// YAML writes the object as a file. An object that does not exist is an empty file.
func (o Object) YAML() string {
	if o.Body == nil {
		return ""
	}
	text, err := yaml.Marshal(o.Body)
	if err != nil { // a tree that was read from YAML can also be written
		return "# " + err.Error() + "\n"
	}
	return string(text)
}

// YAML writes the set as a multi-document file.
func (s *Set) YAML() string {
	documents := make([]string, len(s.Objects))
	for i, o := range s.Objects {
		documents[i] = o.YAML()
	}
	return strings.Join(documents, "---\n")
}

// DeepCopy copies a tree of maps, lists and plain values.
func DeepCopy(node any) any {
	switch node := node.(type) {
	case map[string]any:
		clone := make(map[string]any, len(node))
		for field, value := range node {
			clone[field] = DeepCopy(value)
		}
		return clone
	case []any:
		clone := make([]any, len(node))
		for i, value := range node {
			clone[i] = DeepCopy(value)
		}
		return clone
	}
	return node
}

// Parse reads YAML or JSON documents. source is used in error messages.
func Parse(r io.Reader, source string) (*Set, error) {
	set := &Set{}
	documents := utilyaml.NewYAMLReader(bufio.NewReader(r))
	for number := 1; ; {
		text, err := documents.Read()
		if errors.Is(err, io.EOF) {
			return set, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		empty, err := set.addDocument(text)
		if err != nil {
			return nil, fmt.Errorf("%s, document %d: %w", source, number, err)
		}
		if !empty {
			number++
		}
	}
}

func (s *Set) addDocument(text []byte) (empty bool, err error) {
	raw, err := yaml.YAMLToJSON(text)
	if err != nil {
		return false, err
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true, nil
	}
	var body map[string]any
	if err := utiljson.Unmarshal(raw, &body); err != nil {
		return false, errors.New("this is not a Kubernetes object")
	}
	return false, s.addBody(body)
}

func (s *Set) addBody(body map[string]any) error {
	kind, _ := body["kind"].(string)
	if items, isList := body["items"].([]any); isList && strings.HasSuffix(kind, "List") {
		for i, item := range items {
			itemBody, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("list item %d is not a Kubernetes object", i+1)
			}
			if err := s.addBody(itemBody); err != nil {
				return fmt.Errorf("list item %d: %w", i+1, err)
			}
		}
		return nil
	}
	key, err := keyOf(body)
	if err != nil {
		return err
	}
	if s.Put(Object{Key: key, Body: body}) {
		s.Notes = append(s.Notes, fmt.Sprintf("%s is defined twice, the last one is used", key))
	}
	return nil
}

func keyOf(body map[string]any) (Key, error) {
	version, _ := body["apiVersion"].(string)
	kind, _ := body["kind"].(string)
	if version == "" || kind == "" {
		return Key{}, errors.New("no apiVersion or kind, this is not a Kubernetes object")
	}
	metadata, _ := body["metadata"].(map[string]any)
	name, _ := metadata["name"].(string)
	if name == "" {
		return Key{}, fmt.Errorf("this %s has no metadata.name", kind)
	}
	namespace, _ := metadata["namespace"].(string)
	group, _, hasGroup := strings.Cut(version, "/")
	if !hasGroup {
		group = ""
	}
	return Key{Group: group, Kind: kind, Namespace: namespace, Name: name}, nil
}
