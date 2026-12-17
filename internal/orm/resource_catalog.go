package orm

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// catalogResource records API names separately from the directory containing the views.
// Versions sharing a definition have the same configured fields and relations.
type ResourceInfo struct {
	Definition       schema.GroupVersionKind
	hasSettings      bool
	Plural, Singular string
	ShortNames       []string
	Subresources     []string
	Namespaced       bool
	ScopeKnown       bool
	listable         bool // advertised by live discovery
}

// Discovery may give a resource a singular name unrelated to its Kind.
func (r ResourceInfo) Aliases(kind schema.GroupVersionKind) []string {
	if r.Singular == "" || strings.EqualFold(r.Singular, kind.Kind) {
		return r.ShortNames
	}
	names := []string{r.Singular}
	if kind.Group != "" {
		names = append(names, SchemaName(r.Singular, kind.Group))
	}
	return append(names, r.ShortNames...)
}

func (s ResourceSpec) DefinesRules() bool {
	return s.Model != nil && (s.Model.ID != nil || len(s.Model.Properties) > 0) || s.Virtual != nil || len(s.Versions) != 0 || len(s.Scopes) != 0 || len(s.Relations) != 0
}

func ApiGroupName(group string) string {
	if group == "" {
		return "core"
	}
	return group
}

func SchemaName(resource, group string) string {
	return schema.GroupResource{Group: group, Resource: resource}.String()
}

func (c *Catalog) DefinitionOf(kind schema.GroupVersionKind) schema.GroupVersionKind {
	if info, ok := c.Resources[kind]; ok {
		return info.Definition
	}
	return kind
}

func (c *Catalog) PreferredVersion(kind schema.GroupVersionKind) schema.GroupVersionKind {
	base := c.DefinitionOf(kind)
	if preferred := c.Preferred[base.GroupKind()]; !preferred.Empty() && c.DefinitionOf(preferred) == base {
		return preferred
	}
	return base
}

func (c *Catalog) ResourceForKind(kind schema.GroupVersionKind) schema.GroupResource {
	if name := c.Resources[kind].Plural; name != "" {
		return schema.GroupResource{Group: kind.Group, Resource: name}
	}
	plural, _ := meta.UnsafeGuessKindToResource(kind)
	return plural.GroupResource()
}

func (c *Catalog) ScopeForKind(kind schema.GroupVersionKind) meta.RESTScope {
	if v := c.Virtual[kind]; v != nil {
		kind = v.Root
		if served := c.Preferred[kind.GroupKind()]; !served.Empty() && c.DefinitionOf(served) == c.DefinitionOf(kind) {
			kind = served
		}
	}
	if info := c.Resources[kind]; info.ScopeKnown && !info.Namespaced {
		return meta.RESTScopeRoot
	}
	return meta.RESTScopeNamespace
}

func (c *Catalog) HasSubresource(kind schema.GroupVersionKind, name string) bool {
	return slices.Contains(c.Resources[kind].Subresources, name)
}

func (c *Catalog) RegisterDefinition(kind schema.GroupVersionKind, m ResourceSpec) error {
	if c.Resources == nil {
		c.Resources = make(map[schema.GroupVersionKind]ResourceInfo)
	}
	inventory, err := offlineInventory()
	if err != nil {
		return err
	}
	info, known := c.Resources[kind]
	if !known {
		info = inventory[kind]
	}
	info.Definition = kind
	info.hasSettings = m.DefinesRules()
	c.Resources[kind] = info
	for _, version := range m.Versions {
		if len(validation.IsDNS1035Label(version)) > 0 {
			return fmt.Errorf("invalid API version %q", version)
		}
		other := kind.GroupKind().WithVersion(version)
		alternate, known := c.Resources[other]
		if alternate.hasSettings && alternate.Definition != kind {
			return fmt.Errorf("%s already has a separate resource definition", other)
		}
		if !known {
			alternate = inventory[other]
		}
		alternate.Definition, alternate.hasSettings = kind, info.hasSettings
		c.Resources[other] = alternate
	}
	return nil
}

// Inherit aliases only after every layer has had a chance to override the source.
func (c *Catalog) BindVersions() {
	if c.Scopes == nil {
		c.Scopes = make(map[schema.GroupVersionKind]map[string]*RowScope)
	}
	for kind, info := range c.Resources {
		base := info.Definition
		if kind == base {
			continue
		}
		c.Scopes[kind] = c.Scopes[base]
		c.RelationsByKind[kind] = nil
		for _, edge := range c.RelationsByKind[base] {
			if !edge.supportsVersion(kind.Version) {
				continue
			}
			copy := *edge
			copy.From = kind
			c.RelationsByKind[kind] = append(c.RelationsByKind[kind], &copy)
		}
	}
}

// Use one version per shared definition for implicit intermediates. Explicit
// endpoints keep their requested versions, including when both occur in one query.
func (c *Catalog) Graph(kinds ...schema.GroupVersionKind) Graph {
	return c.relationGraph(false, kinds...)
}

func (c *Catalog) relationGraph(orm bool, kinds ...schema.GroupVersionKind) Graph {
	return c.graphForVersions(orm, func(source schema.GroupVersionKind, e *Association) bool { return e.supportsVersion(source.Version) }, kinds...)
}

func (c *Catalog) graphForVersions(orm bool, available func(schema.GroupVersionKind, *Association) bool, kinds ...schema.GroupVersionKind) Graph {
	chosen := make(map[schema.GroupVersionKind][]schema.GroupVersionKind)
	for _, kind := range kinds {
		base := c.DefinitionOf(kind)
		if !slices.Contains(chosen[base], kind) {
			chosen[base] = append(chosen[base], kind)
		}
	}
	versions := func(kind schema.GroupVersionKind) []schema.GroupVersionKind {
		base := c.DefinitionOf(kind)
		if selected := chosen[base]; len(selected) > 0 {
			return selected
		}
		return []schema.GroupVersionKind{c.PreferredVersion(kind)}
	}
	rels := make(RelationCatalog)
	for from, outgoing := range c.RelationsByKind {
		if c.DefinitionOf(from) != from {
			continue
		}
		for _, source := range versions(from) {
			rels[source] = nil
			for _, edge := range outgoing {
				if !available(source, edge) || !orm && edge.ormOnly() {
					continue
				}
				for _, target := range versions(edge.To) {
					if source == edge.From && target == edge.To {
						rels[source] = append(rels[source], edge)
					} else {
						copy := *edge
						copy.From, copy.To = source, target
						rels[source] = append(rels[source], &copy)
					}
				}
			}
		}
	}
	for _, kind := range kinds {
		if _, ok := rels[kind]; !ok {
			rels[kind] = nil
		}
	}
	return rels.GraphWithSubresources(c.HasSubresource)
}
