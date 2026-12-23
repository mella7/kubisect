// Package delta lists how a bad config differs from a good one, and builds the config you get
// by applying any subset of those differences to the good one.
//
// Listing and building are the same walk over both trees. At every difference the walk either
// writes it down or asks which side to take, so the two can never disagree.
package delta

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/mella7/kubisect/internal/lines"
	"github.com/mella7/kubisect/internal/manifest"
)

// Op is the kind of difference, seen from the good config.
type Op string

// The kinds of difference.
const (
	Add     Op = "add"
	Remove  Op = "remove"
	Replace Op = "replace"
	Reorder Op = "reorder"
)

// Change is one difference that can be applied on its own.
type Change struct {
	// ID is unique and stays the same when other changes are split.
	ID     string
	Object manifest.Key
	Path   Path
	Op     Op
	// Old is the value in the good config, New the one in the bad config. Nil means absent.
	Old, New any
	// Splittable is set when Split can take this change apart.
	Splittable bool
}

// Comparison holds two configs and how closely to look at their differences.
type Comparison struct {
	good, bad *manifest.Set
	split     map[string]bool
	changes   []Change
}

// Compare finds the differences. A block that exists on one side only is one change.
func Compare(good, bad *manifest.Set) *Comparison {
	return inspect(good, bad, map[string]bool{})
}

func inspect(good, bad *manifest.Set, split map[string]bool) *Comparison {
	c := &Comparison{good: good, bad: bad, split: split}
	c.walk(nil, &c.changes)
	return c
}

// Changes returns all differences, in a stable order.
func (c *Comparison) Changes() []Change { return slices.Clone(c.changes) }

// Split returns the same comparison with the given changes taken apart into smaller ones.
func (c *Comparison) Split(ids ...string) *Comparison {
	split := maps.Clone(c.split)
	for _, id := range ids {
		split[id] = true
	}
	return inspect(c.good, c.bad, split)
}

// With returns the good config plus the given changes.
func (c *Comparison) With(ids ...string) *manifest.Set {
	chosen := make(map[string]bool, len(ids))
	for _, id := range ids {
		chosen[id] = true
	}
	return c.walk(chosen, nil)
}

// walk either lists the changes in found, or builds the config with the chosen ones.
func (c *Comparison) walk(chosen map[string]bool, found *[]Change) *manifest.Set {
	built := &manifest.Set{}
	visit := func(key manifest.Key, good, bad side) {
		w := walker{object: key, split: c.split, chosen: chosen, found: found}
		id := strings.Join([]string{key.Group, key.Kind, key.Namespace, key.Name}, "/")
		if got := w.merge(nil, id, good, bad, true); got.ok && found == nil {
			built.Objects = append(built.Objects, manifest.Object{
				Key:  key,
				Body: manifest.DeepCopy(got.value).(map[string]any),
			})
		}
	}
	for _, o := range c.good.Objects {
		var bad side
		if other, ok := c.bad.Get(o.Key); ok {
			bad = side{other.Body, true}
		}
		visit(o.Key, side{o.Body, true}, bad)
	}
	for _, o := range c.bad.Objects {
		if _, inBoth := c.good.Get(o.Key); !inBoth {
			visit(o.Key, side{}, side{o.Body, true})
		}
	}
	return built
}

// side is a value in one of the configs, if it is there.
type side struct {
	value any
	ok    bool
}

type walker struct {
	object manifest.Key
	split  map[string]bool
	chosen map[string]bool
	found  *[]Change
}

// choose is called for every change. While listing it writes the change down, while building
// it takes the side that was asked for.
func (w *walker) choose(change Change, good, bad side) side {
	if w.found != nil {
		change.Object, change.Old, change.New = w.object, good.value, bad.value
		*w.found = append(*w.found, change)
		return good
	}
	if w.chosen[change.ID] {
		return bad
	}
	return good
}

// merge combines one place in both trees. whole is set for values that make no sense in part,
// such as an object or a container that only one side has.
func (w *walker) merge(path Path, id string, good, bad side, whole bool) side {
	switch {
	case !good.ok && !bad.ok:
		return side{}
	case good.ok && bad.ok:
		return w.mergeBoth(path, id, good, bad)
	}

	change := Change{ID: id, Path: path, Op: Add}
	present := bad.value
	if good.ok {
		change.Op, present = Remove, good.value
	}
	if whole {
		return w.choose(change, good, bad)
	}
	switch parts := present.(type) {
	case map[string]any:
		if len(parts) == 1 || len(parts) > 1 && w.split[id] {
			merged := w.mergeMap(path, id, asMap(good), asMap(bad))
			return side{merged, len(merged) > 0}
		}
		change.Splittable = len(parts) > 1
	case []any:
		if !onlyMaps(parts) {
			break
		}
		if len(parts) == 1 || w.split[id] {
			merged := w.mergeList(path, id, asList(good), asList(bad))
			return side{merged, len(merged) > 0}
		}
		change.Splittable = true
	}
	return w.choose(change, good, bad)
}

func (w *walker) mergeBoth(path Path, id string, good, bad side) side {
	if reflect.DeepEqual(good.value, bad.value) {
		return good
	}
	switch g := good.value.(type) {
	case map[string]any:
		if b, ok := bad.value.(map[string]any); ok {
			return side{w.mergeMap(path, id, g, b), true}
		}
	case []any:
		if b, ok := bad.value.([]any); ok {
			return side{w.mergeList(path, id, g, b), true}
		}
	case string:
		if b, ok := bad.value.(string); ok {
			if gLines, bLines := lines.Split(g), lines.Split(b); len(gLines) > 1 || len(bLines) > 1 {
				return w.mergeText(path, id, good, bad, gLines, bLines)
			}
		}
	}
	return w.choose(Change{ID: id, Path: path, Op: Replace}, good, bad)
}

func (w *walker) mergeMap(path Path, id string, good, bad map[string]any) map[string]any {
	fields := slices.Collect(maps.Keys(good))
	for field := range bad {
		if _, inBoth := good[field]; !inBoth {
			fields = append(fields, field)
		}
	}
	slices.Sort(fields)

	merged := make(map[string]any, len(fields))
	for _, field := range fields {
		g, inGood := good[field]
		b, inBad := bad[field]
		if got := w.merge(path.field(field), id+"."+quoted(field), side{g, inGood}, side{b, inBad}, false); got.ok {
			merged[field] = got.value
		}
	}
	return merged
}

func (w *walker) mergeList(path Path, id string, good, bad []any) []any {
	if goodNames, badNames, ok := itemNames(path, good, bad); ok {
		return w.mergeNamed(path, id, good, bad, goodNames, badNames)
	}
	return w.mergeUnnamed(path, id, good, bad)
}

// mergeNamed matches items by name, so that moving one around is not a change to it.
func (w *walker) mergeNamed(path Path, id string, good, bad []any, goodNames, badNames []string) []any {
	items := map[string]any{}
	mergeItem := func(name string, g, b side) {
		if got := w.merge(path.item(name), id+"["+quoted(name)+"]", g, b, true); got.ok {
			items[name] = got.value
		}
	}
	for i, name := range goodNames {
		var b side
		if j := slices.Index(badNames, name); j >= 0 {
			b = side{bad[j], true}
		}
		mergeItem(name, side{good[i], true}, b)
	}
	for j, name := range badNames {
		if !slices.Contains(goodNames, name) {
			mergeItem(name, side{}, side{bad[j], true})
		}
	}

	first, second := goodNames, badNames
	if !slices.Equal(shared(goodNames, badNames), shared(badNames, goodNames)) {
		order := Change{ID: id + "[order]", Path: path, Op: Reorder}
		if w.choose(order, side{goodNames, true}, side{badNames, true}); w.chosen[order.ID] {
			first, second = badNames, goodNames
		}
	}
	return arrange(items, first, second)
}

// arrange puts the items in the order of first. Items only second knows go right after the
// one they follow there.
func arrange(items map[string]any, first, second []string) []any {
	var order []string
	for _, name := range first {
		if _, there := items[name]; there {
			order = append(order, name)
		}
	}
	for i, name := range second {
		if _, there := items[name]; !there || slices.Contains(order, name) {
			continue
		}
		at := 0
		for _, before := range slices.Backward(second[:i]) {
			if k := slices.Index(order, before); k >= 0 {
				at = k + 1
				break
			}
		}
		order = slices.Insert(order, at, name)
	}
	arranged := make([]any, len(order))
	for i, name := range order {
		arranged[i] = items[name]
	}
	return arranged
}

// mergeUnnamed matches items by content: equal ones stay, and what differs between them is
// paired up by position.
func (w *walker) mergeUnnamed(path Path, id string, good, bad []any) []any {
	merged := []any{}
	keep := func(got side) {
		if got.ok {
			merged = append(merged, got.value)
		}
	}
	at := 0
	for _, b := range lines.Blocks(encode(good), encode(bad)) {
		merged = append(merged, good[at:b.Old[0]]...)
		at = b.Old[1]
		paired := min(b.Old[1]-b.Old[0], b.New[1]-b.New[0])
		for i := range paired {
			g, j := b.Old[0]+i, b.New[0]+i
			keep(w.merge(path.item(strconv.Itoa(j)), fmt.Sprintf("%s[%d=%d]", id, g, j), side{good[g], true}, side{bad[j], true}, true))
		}
		for g := b.Old[0] + paired; g < b.Old[1]; g++ {
			keep(w.merge(path.item(strconv.Itoa(g)), fmt.Sprintf("%s[%d-]", id, g), side{good[g], true}, side{}, true))
		}
		for j := b.New[0] + paired; j < b.New[1]; j++ {
			keep(w.merge(path.item(strconv.Itoa(j)), fmt.Sprintf("%s[+%d]", id, j), side{}, side{bad[j], true}, true))
		}
	}
	return append(merged, good[at:]...)
}

// mergeText handles files embedded in a ConfigMap, a Secret or a script, line by line.
func (w *walker) mergeText(path Path, id string, good, bad side, goodLines, badLines []string) side {
	blocks := lines.Blocks(goodLines, badLines)
	if len(blocks) > 1 && !w.split[id] {
		return w.choose(Change{ID: id, Path: path, Op: Replace, Splittable: true}, good, bad)
	}
	var merged strings.Builder
	at := 0
	for _, b := range blocks {
		merged.WriteString(strings.Join(goodLines[at:b.Old[0]], ""))
		at = b.Old[1]
		g := side{strings.Join(goodLines[b.Old[0]:b.Old[1]], ""), true}
		j := side{strings.Join(badLines[b.New[0]:b.New[1]], ""), true}
		change := Change{ID: fmt.Sprintf("%s:%d-%d,%d-%d", id, b.Old[0], b.Old[1], b.New[0], b.New[1]), Path: path.line(b.New[0] + 1), Op: Replace}
		switch {
		case b.Old[0] == b.Old[1]:
			change.Op, g = Add, side{}
		case b.New[0] == b.New[1]:
			change.Op, change.Path, j = Remove, path.line(b.Old[0]+1), side{}
		}
		if got := w.choose(change, g, j); got.ok {
			merged.WriteString(got.value.(string))
		}
	}
	merged.WriteString(strings.Join(goodLines[at:], ""))
	return side{merged.String(), true}
}

// naming lists the fields that tell list items apart, in the order they are tried. The first
// field of an entry must be there, the others are added when they are.
var naming = [][]string{
	{"name"}, {"mountPath"}, {"devicePath"}, {"key"}, {"containerPort", "protocol"},
	{"port", "protocol"}, {"host"}, {"path"}, {"ip"}, {"topologyKey"},
}

// itemNames names the items of both lists, if there is a field that identifies them.
func itemNames(path Path, good, bad []any) (goodNames, badNames []string, ok bool) {
	for _, fields := range naming {
		goodNames, ok = namesBy(fields, good)
		if !ok {
			continue
		}
		if badNames, ok = namesBy(fields, bad); !ok {
			continue
		}
		// The only container, port or ingress rule is the same one, even under a new name.
		if len(good) == 1 && len(bad) == 1 && (path.EndsWith("containers") || path.EndsWith("ports") || path.EndsWith("rules")) {
			badNames = goodNames
		}
		return goodNames, badNames, true
	}
	return nil, nil, false
}

func namesBy(fields []string, items []any) ([]string, bool) {
	names := make([]string, 0, len(items))
	for _, item := range items {
		body, ok := item.(map[string]any)
		if !ok || body[fields[0]] == nil {
			return nil, false
		}
		name := fmt.Sprint(body[fields[0]])
		for _, field := range fields[1:] {
			if more, there := body[field]; there {
				name += "/" + fmt.Sprint(more)
			}
		}
		if slices.Contains(names, name) {
			return nil, false
		}
		names = append(names, name)
	}
	return names, true
}

// shared returns the names that are also in the other list, in their own order.
func shared(names, others []string) []string {
	var both []string
	for _, name := range names {
		if slices.Contains(others, name) {
			both = append(both, name)
		}
	}
	return both
}

func onlyMaps(items []any) bool {
	for _, item := range items {
		if _, ok := item.(map[string]any); !ok {
			return false
		}
	}
	return len(items) > 0
}

func asMap(s side) map[string]any {
	m, _ := s.value.(map[string]any)
	return m
}

func asList(s side) []any {
	l, _ := s.value.([]any)
	return l
}

func quoted(name string) string {
	if strings.ContainsAny(name, ".[]:\"") {
		return strconv.Quote(name)
	}
	return name
}

func encode(items []any) []string {
	encoded := make([]string, len(items))
	for i, item := range items {
		text, _ := json.Marshal(item) // plain trees always encode, with sorted fields
		encoded[i] = string(text)
	}
	return encoded
}
