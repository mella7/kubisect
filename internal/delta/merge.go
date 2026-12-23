package delta

import (
	"maps"
	"reflect"
	"slices"

	"github.com/mella7/kubisect/internal/manifest"
)

// Merge applies to ours what changed between base and theirs. Where both changed the same
// value in different ways, theirs wins.
func Merge(base, ours, theirs *manifest.Set) *manifest.Set {
	merged := &manifest.Set{}
	add := func(key manifest.Key) {
		at := func(set *manifest.Set) side {
			o, ok := set.Get(key)
			return side{o.Body, ok}
		}
		if got := mergeThree(nil, at(base), at(ours), at(theirs)); got.ok {
			merged.Put(manifest.Object{Key: key, Body: manifest.DeepCopy(got.value).(map[string]any)})
		}
	}
	for _, o := range ours.Objects {
		add(o.Key)
	}
	for _, o := range theirs.Objects {
		if _, done := ours.Get(o.Key); !done {
			add(o.Key)
		}
	}
	return merged
}

func mergeThree(path Path, base, ours, theirs side) side {
	switch {
	case equal(base, theirs):
		return ours
	case equal(base, ours), equal(ours, theirs):
		return theirs
	case !ours.ok || !theirs.ok:
		return theirs
	}
	if o, t := asMap(ours), asMap(theirs); o != nil && t != nil {
		b := asMap(base)
		merged := map[string]any{}
		for _, field := range slices.Sorted(maps.Keys(union(o, t))) {
			if got := mergeThree(path.field(field), lookup(b, field), lookup(o, field), lookup(t, field)); got.ok {
				merged[field] = got.value
			}
		}
		return side{merged, true}
	}
	if o, t := asList(ours), asList(theirs); o != nil && t != nil {
		if merged, ok := mergeThreeLists(path, asList(base), o, t); ok {
			return side{merged, true}
		}
	}
	return theirs
}

func mergeThreeLists(path Path, base, ours, theirs []any) ([]any, bool) {
	for _, fields := range naming {
		baseNames, ok1 := namesBy(fields, base)
		ourNames, ok2 := namesBy(fields, ours)
		theirNames, ok3 := namesBy(fields, theirs)
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		at := func(names []string, items []any, name string) side {
			if i := slices.Index(names, name); i >= 0 {
				return side{items[i], true}
			}
			return side{}
		}
		items := map[string]any{}
		for _, name := range slices.Concat(ourNames, theirNames) {
			if got := mergeThree(path.item(name), at(baseNames, base, name), at(ourNames, ours, name), at(theirNames, theirs, name)); got.ok {
				items[name] = got.value
			}
		}
		return arrange(items, ourNames, theirNames), true
	}
	return nil, false
}

func equal(a, b side) bool {
	return a.ok == b.ok && (!a.ok || reflect.DeepEqual(a.value, b.value))
}

func lookup(m map[string]any, field string) side {
	value, ok := m[field]
	return side{value, ok}
}

func union(a, b map[string]any) map[string]any {
	all := maps.Clone(a)
	maps.Copy(all, b)
	return all
}
