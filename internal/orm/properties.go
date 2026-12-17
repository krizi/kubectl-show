package orm

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type propertySpec struct {
	Type       string                  `yaml:"type"`
	Path       string                  `yaml:"path"`
	Required   bool                    `yaml:"required"`
	Properties map[string]propertySpec `yaml:"properties"`
	Items      *propertySpec           `yaml:"items"`
	Values     *propertySpec           `yaml:"values"`
}

type Property struct {
	Kind     string
	Path     string
	fields   []string
	Required bool
	Members  map[string]*Property
	Element  *Property
}

type Entity struct {
	Name       string
	ID         []string
	Properties map[string]*Property
}

var EntityColumns = []string{"id", "label", "name", "namespace", "kind", "apiVersion", "origin", "document", "parentId", "parentKind", "parentName"}

func IsEntityColumn(name string) bool { return slices.Contains(EntityColumns, name) }

func CompileEntity(previous *Entity, e *EntitySpec) (*Entity, error) {
	m := &Entity{Name: e.Name, Properties: map[string]*Property{}}
	if previous != nil {
		if previous.Name != e.Name {
			return nil, fmt.Errorf("entity name already declared as %q", previous.Name)
		}
		m.ID = previous.ID
		maps.Copy(m.Properties, previous.Properties)
	}
	for _, name := range slices.Sorted(maps.Keys(e.Properties)) {
		if IsEntityColumn(name) || !IsIdentifier(name) {
			return nil, fmt.Errorf("invalid or reserved property name %q", name)
		}
		p, err := compileProperty(e.Properties[name], "."+name)
		if err != nil {
			return nil, fmt.Errorf("property %s: %w", name, err)
		}
		m.Properties[name] = p
	}
	if e.ID != nil {
		m.ID = e.ID
	}
	if m.ID == nil && strings.HasPrefix(e.Source.APIVersion, VirtualGroup+"/") {
		m.ID = []string{"parentId", "name"}
	}
	if m.ID != nil && len(m.ID) == 0 {
		return nil, fmt.Errorf("id requires at least one key property")
	}
	seen := map[string]bool{}
	for _, name := range m.ID {
		if seen[name] {
			return nil, fmt.Errorf("duplicate id property %q", name)
		}
		seen[name] = true
		switch name {
		case "name", "namespace":
			continue
		case "parentId":
			if strings.HasPrefix(e.Source.APIVersion, VirtualGroup+"/") {
				continue
			}
		}
		p := m.Properties[name]
		if p == nil || p.Kind == "component" || p.Kind == "map" || p.Kind == "list" {
			return nil, fmt.Errorf("id requires a scalar property, got %q", name)
		}
	}
	return m, nil
}

func compileProperty(spec propertySpec, defaultPath string) (*Property, error) {
	raw := spec.Path
	if raw == "" {
		raw = defaultPath
	}
	if raw == "." {
		raw = "@"
	}
	fields, err := staticFieldPath(raw)
	if err != nil {
		return nil, err
	}
	p := &Property{Kind: spec.Type, Path: raw, fields: fields, Required: spec.Required}
	if spec.Properties != nil && p.Kind != "component" || spec.Items != nil && p.Kind != "list" || spec.Values != nil && p.Kind != "map" {
		return nil, fmt.Errorf("properties, items and values apply to component, list and map respectively")
	}
	switch p.Kind {
	case "string", "integer", "number", "boolean", "timestamp":
	case "component":
		if len(spec.Properties) == 0 {
			return nil, fmt.Errorf("component needs properties")
		}
		p.Members = map[string]*Property{}
		for _, name := range slices.Sorted(maps.Keys(spec.Properties)) {
			if !IsIdentifier(name) {
				return nil, fmt.Errorf("invalid component property %q", name)
			}
			child, err := compileProperty(spec.Properties[name], "."+name)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			p.Members[name] = child
		}
	case "list", "map":
		elem := spec.Items
		if p.Kind == "map" {
			elem = spec.Values
		}
		if elem != nil {
			p.Element, err = compileProperty(*elem, "@")
			if err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("unknown property type %q", p.Kind)
	}
	return p, nil
}

type entityValueError struct {
	message string
	missing bool
}

func (e *entityValueError) Error() string { return e.message }

func (p *Property) read(data any, name string) (any, error) {
	v := FieldAt(data, p.fields)
	if v == nil {
		if p.Required {
			return nil, &entityValueError{message: "required property " + name + " is missing", missing: true}
		}
		return nil, nil
	}
	switch x := v.(type) {
	case string:
		if p.Kind == "string" {
			return x, nil
		}
		if p.Kind == "timestamp" {
			if instant, err := time.Parse(time.RFC3339Nano, x); err == nil {
				return instant.UTC().Format("2006-01-02T15:04:05.000000000Z"), nil
			}
		}
	case int64, int32, int:
		if p.Kind == "integer" || p.Kind == "number" {
			return x, nil
		}
	case float64:
		if p.Kind == "number" {
			return x, nil
		}
	case bool:
		if p.Kind == "boolean" {
			return x, nil
		}
	case map[string]any:
		switch p.Kind {
		case "component":
			return projectProperties(p.Members, x, name+".")
		case "map":
			if p.Element == nil {
				return x, nil
			}
			m := make(map[string]any, len(x))
			for _, k := range slices.Sorted(maps.Keys(x)) {
				value, err := p.Element.read(x[k], name+"["+k+"]")
				if err != nil {
					return nil, err
				}
				m[k] = value
			}
			return m, nil
		}
	case []any:
		if p.Kind == "list" {
			if p.Element == nil {
				return x, nil
			}
			list := make([]any, len(x))
			for i, item := range x {
				value, err := p.Element.read(item, fmt.Sprintf("%s[%d]", name, i))
				if err != nil {
					return nil, err
				}
				list[i] = value
			}
			return list, nil
		}
	}
	return nil, &entityValueError{message: fmt.Sprintf("property %s expects %s, got %T", name, p.Kind, v)}
}

func projectProperties(properties map[string]*Property, obj any, prefix string) (map[string]any, error) {
	out := make(map[string]any, len(properties))
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		v, err := properties[name].read(obj, prefix+name)
		if err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, nil
}

type Record struct {
	Properties map[string]any
	ID         any
	Key        string
	Parent     string
}

func (c *Catalog) EntityID(kind schema.GroupVersionKind) []string {
	model := c.Model(kind)
	switch {
	case model != nil && len(model.ID) > 0:
		return model.ID
	case c.Virtual[kind] != nil:
		return []string{"parentId", "name"}
	case model != nil && c.ScopeForKind(kind).Name() == meta.RESTScopeNameRoot:
		return []string{"name"}
	default:
		return []string{"namespace", "name"}
	}
}

// Identity is qualified by the API group and kind, independent of the served
// version. A virtual entity's parent key also distinguishes identically named
// Pods and controller templates.
func (s *Snapshot) Record(o *unstructured.Unstructured) (Record, error) {
	var row Record
	k := o.GroupVersionKind()
	m := s.Catalog.Model(k)
	id := s.Catalog.EntityID(k)
	if m != nil {
		var err error
		row.Properties, err = projectProperties(m.Properties, o.Object, m.Name+".")
		if err != nil {
			return row, err
		}
	}
	if v := s.VirtualRows[o]; v != nil {
		parent, err := s.Record(v.Parent)
		if err != nil {
			return row, err
		}
		row.Parent = parent.Key
	}
	values := make([]any, 0, len(id))
	for _, name := range id {
		var value any
		switch name {
		case "name":
			value = o.GetName()
		case "namespace":
			value = o.GetNamespace()
		case "parentId":
			if row.Parent != "" {
				value = row.Parent
			}
		default:
			value = row.Properties[name]
		}
		if value == nil {
			return row, &entityValueError{message: "id property " + name + " is missing", missing: true}
		}
		values = append(values, value)
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return row, err
	}
	row.ID = string(encoded)
	if len(values) == 1 {
		row.ID = values[0]
	}
	key, err := json.Marshal([]any{k.Group, k.Kind, values})
	row.Key = string(key)
	return row, err
}

// A value-derived projection can require external data. Evaluate that projection
// during CI only when it declares properties or an application-defined key.
func (c *Catalog) sortedMappedVirtuals() []schema.GroupVersionKind {
	var kinds []schema.GroupVersionKind
	for k, v := range c.Virtual {
		m := c.models[k]
		hasRefs := slices.ContainsFunc(c.RelationsByKind[k], func(e *Association) bool { return !e.projectionSource && e.Children == nil })
		if v.Projection == nil || hasRefs || (m != nil && (len(m.Properties) > 0 || !slices.Equal(m.ID, []string{"parentId", "name"}))) {
			kinds = append(kinds, k)
		}
	}
	slices.SortFunc(kinds, func(a, b schema.GroupVersionKind) int { return strings.Compare(a.String(), b.String()) })
	return kinds
}

func (s *Snapshot) Location(obj *unstructured.Unstructured) (string, string) {
	label := Label(obj)
	for row := s.VirtualRows[obj]; row != nil; row = s.VirtualRows[obj] {
		obj = row.Parent
		label += " in " + Label(obj)
	}
	return label, s.files[CacheKey(obj)]
}
