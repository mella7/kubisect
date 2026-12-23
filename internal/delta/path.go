package delta

import (
	"slices"
	"strconv"
	"strings"
)

// Step is one move down the tree: into a field, a list item, or a line of an embedded file.
type Step struct {
	Field string
	// Item is the name of a list item ("web"), or its position when items have no names.
	Item string
	// Line is where a changed block starts in a multi-line text.
	Line int
}

// Path leads from an object to the place that changed. It is empty for a whole object.
type Path []Step

func (p Path) field(name string) Path { return append(slices.Clone(p), Step{Field: name}) }
func (p Path) item(name string) Path  { return append(slices.Clone(p), Step{Item: name}) }
func (p Path) line(number int) Path   { return append(slices.Clone(p), Step{Line: number}) }

func (p Path) String() string {
	var b strings.Builder
	for i, step := range p {
		switch {
		case step.Item != "":
			b.WriteString("[" + step.Item + "]")
		case step.Line > 0:
			b.WriteString(":" + strconv.Itoa(step.Line))
		case strings.ContainsAny(step.Field, "./"):
			b.WriteString("[" + step.Field + "]")
		default:
			if i > 0 {
				b.WriteByte('.')
			}
			b.WriteString(step.Field)
		}
	}
	return b.String()
}

// Short is String without the long way down to the pod spec.
func (p Path) Short() string {
	long := p.String()
	for _, prefix := range []string{"spec.jobTemplate.spec.template.spec.", "spec.template.spec."} {
		if short, found := strings.CutPrefix(long, prefix); found {
			return short
		}
	}
	return long
}

// End is Short without as much of the beginning as it takes to fit into so many letters. The
// last field is always there.
func (p Path) End(letters int) string {
	text := p.Short()
	for i, step := range p {
		if len(text) <= letters {
			break
		}
		if step.Field != "" {
			text = p[i:].String()
		}
	}
	return text
}

// Fields returns the field names only, without list items and lines.
func (p Path) Fields() []string {
	var fields []string
	for _, step := range p {
		if step.Field != "" {
			fields = append(fields, step.Field)
		}
	}
	return fields
}

// EndsWith tells whether the last fields are these.
func (p Path) EndsWith(fields ...string) bool {
	all := p.Fields()
	return len(all) >= len(fields) && slices.Equal(all[len(all)-len(fields):], fields)
}

// Has tells whether the path goes through this field.
func (p Path) Has(field string) bool { return slices.Contains(p.Fields(), field) }

// Item returns the name of the list item chosen under this field, for example "web" for
// "containers" in containers[web].image.
func (p Path) Item(field string) string {
	for i, step := range p {
		if step.Field == field && i+1 < len(p) {
			return p[i+1].Item
		}
	}
	return ""
}

// Container returns the container this path is about, if any.
func (p Path) Container() string {
	if name := p.Item("containers"); name != "" {
		return name
	}
	return p.Item("initContainers")
}
