package orm

import (
	"context"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A property reference compares authored scalar values. For example, two
// operators can share an account number even when their object names differ.
type propertyReference struct{ source, target string }

type propertyIndexKey struct {
	kind     schema.GroupVersionKind
	property string
}

func (c *Catalog) referenceProperty(kind schema.GroupVersionKind, name string, runtimeScope bool) (*Property, error) {
	m := c.Model(kind)
	if name == "id" {
		if m != nil && m.ID == nil && ((!runtimeScope && !c.Resources[kind].ScopeKnown) || c.ScopeForKind(kind).Name() == meta.RESTScopeNameRoot) {
			name = "name"
		} else if m == nil || len(m.ID) != 1 {
			return nil, fmt.Errorf("%s.id needs a single mapped key for propertyRef", kind.Kind)
		} else {
			name = m.ID[0]
		}
	}
	switch name {
	case "name", "namespace":
		return &Property{Kind: "string", fields: []string{"metadata", name}}, nil
	}
	if m != nil {
		if p := m.Properties[name]; p != nil && p.Kind != "list" && p.Kind != "map" && p.Kind != "component" {
			return p, nil
		}
	}
	return nil, fmt.Errorf("%s.%s must be a mapped scalar property", kind.Kind, name)
}

func (p *propertyReference) Validate(c *Catalog, e *Association) error {
	left, err := c.referenceProperty(e.From, p.source, false)
	if err != nil {
		return err
	}
	right, err := c.referenceProperty(e.To, p.target, false)
	if err != nil {
		return err
	}
	if left.Kind != right.Kind {
		return fmt.Errorf("propertyRef compares %s with %s", left.Kind, right.Kind)
	}
	return nil
}

func (p *Property) indexValue(o *unstructured.Unstructured, name string) (string, error) {
	value, err := p.read(o.Object, name)
	if err != nil {
		return "", fmt.Errorf("%s: %w", Label(o), err)
	}
	if value == nil {
		return "", nil
	}
	encoded, err := json.Marshal(value)
	return string(encoded), err
}

func (s *Snapshot) byProperty(ctx context.Context, o *unstructured.Unstructured, step Step) ([]*unstructured.Unstructured, string, error) {
	if !step.Reverse && !step.Edge.supportsVersion(o.GroupVersionKind().Version) {
		return nil, "", nil
	}
	ref := step.Edge.PropertyRef
	from, to := ref.source, ref.target
	if step.Reverse {
		from, to = to, from
	}
	prop, err := s.Catalog.referenceProperty(o.GroupVersionKind(), from, true)
	if err != nil {
		return nil, "", err
	}
	value, err := prop.indexValue(o, from)
	if err != nil || value == "" {
		return nil, value, err
	}
	kind := step.Target()
	key := propertyIndexKey{kind, to}
	index := s.propertyIndexes[key]
	if index == nil {
		dest, err := s.Catalog.referenceProperty(kind, to, true)
		if err != nil {
			return nil, value, err
		}
		items, err := s.Objects(ctx, kind)
		if err != nil {
			return nil, value, err
		}
		index = map[string][]*unstructured.Unstructured{}
		for _, item := range items {
			v, err := dest.indexValue(item, to)
			if err != nil {
				return nil, value, err
			}
			if v != "" {
				index[v] = append(index[v], item)
			}
		}
		if s.propertyIndexes == nil {
			s.propertyIndexes = map[propertyIndexKey]map[string][]*unstructured.Unstructured{}
		}
		s.propertyIndexes[key] = index
	}
	var matches []*unstructured.Unstructured
	for _, candidate := range index[value] {
		if step.Reverse && !step.Edge.supportsVersion(candidate.GroupVersionKind().Version) {
			continue
		}
		if ns := o.GetNamespace(); ns == "" || candidate.GetNamespace() == "" || ns == candidate.GetNamespace() {
			matches = append(matches, candidate)
		}
	}
	return matches, value, nil
}
