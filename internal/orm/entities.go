package orm

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Build the same namespace of types and associations as a query, without
// handing the planner any Kubernetes objects or a live resource client.
func (c *Catalog) SchemaSnapshot() *Snapshot {
	reader := NewReader(nil, nil, c.fileMapper(), nil, PageSize, "")
	reader.Catalog, reader.Local = c, &FileSnapshot{}
	return &Snapshot{Reader: reader}
}

func KindName(k schema.GroupVersionKind) string { return k.GroupVersion().String() + "/" + k.Kind }

// Model returns the entity declaration shared by compatible versions of a kind.
func (c *Catalog) Model(kind schema.GroupVersionKind) *Entity {
	return c.models[c.DefinitionOf(kind)]
}

func (c *Catalog) EntityName(k schema.GroupVersionKind) string {
	if m := c.Model(k); m != nil {
		return m.Name
	}
	return k.Kind
}

type EntityType struct {
	Name string
	Kind schema.GroupVersionKind
}

func (s *Snapshot) EntityTypes() []EntityType {
	// List each logical mapping once, even if multiple served versions share it.
	var index *RelationIndex
	if local, ok := s.Mapper.(*FileMapper); ok {
		index = local.Index
	} else {
		index = s.Catalog.RelationIndex()
	}
	records := make([]EntityType, 0, len(index.labels))
	seen := map[schema.GroupVersionKind]bool{}
	for k := range index.labels {
		base := s.Catalog.DefinitionOf(k)
		if seen[base] {
			continue
		}
		seen[base] = true
		k = s.Catalog.PreferredVersion(base)
		name := s.Catalog.EntityName(k)
		if resolved, err := s.EntityKind(name); err != nil || s.Catalog.DefinitionOf(resolved) != base {
			name = KindName(k)
		}
		records = append(records, EntityType{name, k})
	}
	slices.SortFunc(records, func(a, b EntityType) int { return strings.Compare(a.Name, b.Name) })
	return records
}

func (s *Snapshot) NamedRelations(kind schema.GroupVersionKind) []Step {
	return s.Graph(kind).NamedSteps(kind)
}

func (g Graph) NamedSteps(kind schema.GroupVersionKind, name ...string) []Step {
	var steps []Step
	for _, neighbor := range g[kind] {
		for _, e := range neighbor.Edge.Alternatives() {
			step := Step{Edge: e, Reverse: neighbor.Reverse}
			if len(name) == 0 || step.MatchesName(name[0]) {
				steps = append(steps, step)
			}
		}
	}
	return steps
}

// A polymorphic association may appear on one entity with several concrete
// targets. Its declaration and direction still identify a single property.
func (c *Catalog) ValidateAssociationNames() error {
	type declaration struct {
		source  schema.GroupVersionKind
		id      string
		reverse bool
	}
	g := c.graphForVersions(true, func(_ schema.GroupVersionKind, _ *Association) bool { return true })
	kinds := slices.Collect(maps.Keys(g))
	slices.SortFunc(kinds, func(a, b schema.GroupVersionKind) int { return strings.Compare(KindName(a), KindName(b)) })
	for _, kind := range kinds {
		names := map[string]declaration{}
		for _, neighbor := range g[kind] {
			for _, edge := range neighbor.Edge.Alternatives() {
				step := Step{Edge: edge, Reverse: neighbor.Reverse}
				name := step.Name()
				key := strings.ToLower(name)
				owner := declaration{c.DefinitionOf(edge.From), edge.ID, step.Reverse}
				if prev, exists := names[key]; exists && prev != owner {
					return fmt.Errorf("ambiguous association name %s.%s from %s.%s and %s.%s", c.EntityName(kind), name, KindName(prev.source), prev.id, KindName(owner.source), owner.id)
				}
				names[key] = owner
			}
		}
	}
	return nil
}

func (step Step) Cardinality() string {
	value := step.Edge.Cardinality
	if value == "" && step.Edge.Children != nil {
		value = "one-to-many"
	}
	if step.Reverse {
		switch value {
		case "many-to-one":
			return "one-to-many"
		case "one-to-many":
			return "many-to-one"
		}
	}
	return value
}

func (step Step) Resolver() string {
	if step.Edge.Children != nil {
		if step.Reverse {
			return "virtual parent"
		}
		return "virtual children"
	}
	return step.Edge.Via
}
