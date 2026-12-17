package orm

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The two resources store independent references. Inverse navigation alone
// cannot tell whether the reference written on the other resource agrees.
type reciprocalSpec struct {
	Association  string `yaml:"association"`
	RequiredWhen *struct {
		Path   string `yaml:"path"`
		Equals string `yaml:"equals"`
	} `yaml:"requiredWhen"`
}

type reciprocalBinding struct {
	name      string
	condition *referenceCondition
	back      *Association
}

func (r *reciprocalSpec) compile(rel RelationSpec) (*reciprocalBinding, error) {
	if r.Association == "" || rel.Cardinality != "one-to-one" || rel.To.Kind == "" || (rel.Via != "nameRef" && rel.Via != "objectRef") {
		return nil, fmt.Errorf("reciprocal requires a named association and a fixed one-to-one nameRef or objectRef")
	}
	b := &reciprocalBinding{name: r.Association}
	if when := r.RequiredWhen; when != nil {
		path, err := staticFieldPath(when.Path)
		if err != nil || len(path) == 0 || when.Equals == "" {
			return nil, fmt.Errorf("reciprocal.requiredWhen requires a field path and an equals value")
		}
		b.condition = &referenceCondition{path: path, value: when.Equals}
	}
	return b, nil
}

func (c *Catalog) BindReciprocal(edge *Association) error {
	var match *Association
	for _, back := range c.RelationsByKind.ForKind(edge.To) {
		if (Step{Edge: back}).MatchesName(edge.Reciprocal.name) {
			if match != nil {
				return fmt.Errorf("%s.%s: reciprocal %s.%s has multiple target types", edge.From.Kind, edge.ID, edge.To.Kind, back.ID)
			}
			match = back
		}
	}
	if match == nil || match.AnyTarget || !readsReferences(match) || match.Cardinality != "one-to-one" || c.DefinitionOf(match.To) != c.DefinitionOf(edge.From) {
		return fmt.Errorf("%s.%s: reciprocal %s.%s must be a one-to-one reference back to %s", edge.From.Kind, edge.ID, edge.To.Kind, edge.Reciprocal.name, edge.From.Kind)
	}
	binding := *edge.Reciprocal
	binding.back = match
	edge.Reciprocal = &binding
	return nil
}

func (b *reciprocalBinding) required(obj *unstructured.Unstructured) bool {
	return b != nil && b.condition != nil && FieldAt(obj.Object, b.condition.path) == b.condition.value
}

func (s *Snapshot) checkReciprocal(obj, to *unstructured.Unstructured, b *reciprocalBinding) (string, error) {
	kind := obj.GroupVersionKind()
	back, err := b.back.References(to, s.Catalog.ResourceForKind(kind))
	if err != nil {
		return "", err
	}
	if len(back) == 0 && !b.required(obj) {
		return "", nil // one-sided prebinding
	}
	scope := &meta.RESTMapping{Scope: s.Catalog.ScopeForKind(kind)}
	if slices.ContainsFunc(back, func(r RelationTarget) bool { return r.matches(to, obj, scope) }) {
		return "", nil
	}
	return fmt.Sprintf("reciprocal %s.%s (%s) must refer to %s", Label(to), b.back.ID, strings.Join(b.back.fields, ", "), Label(obj)), nil
}
