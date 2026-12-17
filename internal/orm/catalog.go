package orm

import (
	"fmt"
	"maps"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Catalog contains the resource definitions used to map Kubernetes objects and their associations.
type Catalog struct {
	entityNames     map[string]schema.GroupVersionKind
	models          map[schema.GroupVersionKind]*Entity
	RelationsByKind RelationCatalog
	Scopes          map[schema.GroupVersionKind]map[string]*RowScope
	Resources       map[schema.GroupVersionKind]ResourceInfo
	Virtual         map[schema.GroupVersionKind]*VirtualResource
	Preferred       map[schema.GroupKind]schema.GroupVersionKind
	additionalKinds map[schema.GroupVersionKind]bool
}

// IncludeKind makes a kind declared only by a column or layout available to discovery.
func (c *Catalog) IncludeKind(kind schema.GroupVersionKind) {
	if kind.Empty() {
		return
	}
	if c.additionalKinds == nil {
		c.additionalKinds = make(map[schema.GroupVersionKind]bool)
	}
	c.additionalKinds[kind] = true
}

// CompileMappings builds the object model from the Resource documents in overlay order.
// The aligned definitions let the display catalog consume Resource render templates without decoding the YAML again.
func CompileMappings(layers [][]manifest.Document) (*Catalog, [][]ResourceSpec, error) {
	names, err := registerEntityNames(layers)
	if err != nil {
		return nil, nil, err
	}
	c := &Catalog{entityNames: names, models: make(map[schema.GroupVersionKind]*Entity)}
	// Resolve every entity and its overlay properties before compiling joins.
	// A join can use a forward declaration or inherit a remapped property.
	definitions := make([][]ResourceSpec, len(layers))
	podSpecPaths := make(map[KindSpec]string)
	for i, layer := range layers {
		definitions[i] = make([]ResourceSpec, len(layer))
		for j, doc := range layer {
			if doc.Kind != manifest.Resource {
				continue
			}
			def, err := DecodeResource(doc, names)
			if err != nil {
				return nil, nil, err
			}
			definitions[i][j] = def
			if e := def.Model; e != nil {
				if e.PodSpecPath != "" {
					podSpecPaths[def.Resource] = e.PodSpecPath
				}
				kind, err := e.Source.GVK()
				if err != nil {
					return nil, nil, fmt.Errorf("%s: entity.source: %w", doc.Location(), err)
				}
				c.models[kind], err = CompileEntity(c.models[kind], e)
				if err != nil {
					return nil, nil, fmt.Errorf("%s: entity %s: %w", doc.Location(), e.Name, err)
				}
			}
		}
	}
	for i, layer := range layers {
		// Expand the effective path once, at the lowest layer. An overlay can
		// move the PodSpec while inheriting an explicitly customized association.
		for j := range definitions[i] {
			def := &definitions[i][j]
			if root := podSpecPaths[def.Resource]; root != "" {
				if err := def.IncludePodSpec(root, names); err != nil {
					return nil, nil, fmt.Errorf("%s: %w", layer[j].Location(), err)
				}
				delete(podSpecPaths, def.Resource)
			}
		}
		if err := c.addMappings(layer, definitions[i]); err != nil {
			return nil, nil, err
		}
	}
	if err := c.bindMappings(); err != nil {
		return nil, nil, err
	}
	return c, definitions, nil
}

func (c *Catalog) addMappings(layer []manifest.Document, defs []ResourceSpec) error {
	resources := make(map[schema.GroupVersionKind]string)
	ruleVersions := make(map[schema.GroupVersionKind]string)
	for i, doc := range layer {
		if doc.Kind != manifest.Resource {
			continue
		}
		def := defs[i]
		kind, err := def.Resource.GVK()
		if err != nil {
			return fmt.Errorf("%s: spec.resource: %w", doc.Location(), err)
		}
		if previous, ok := resources[kind]; ok {
			return fmt.Errorf("both %s and %s define %s", previous, doc.Location(), kind)
		}
		resources[kind] = doc.Location()
		if def.DefinesRules() {
			for _, version := range append([]string{kind.Version}, def.Versions...) {
				k := kind.GroupKind().WithVersion(version)
				if previous, ok := ruleVersions[k]; ok {
					return fmt.Errorf("both %s and %s define rules for %s", previous, doc.Location(), k)
				}
				ruleVersions[k] = doc.Location()
			}
		}
		if err := c.AddResource(kind, def, doc.Location()); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) bindMappings() error {
	c.BindVersions()
	if err := c.BindVirtualResources(); err != nil {
		return err
	}
	if err := c.ValidateAssociationNames(); err != nil {
		return err
	}
	for _, edges := range c.RelationsByKind {
		for _, edge := range edges {
			if edge.Reciprocal != nil {
				if err := c.BindReciprocal(edge); err != nil {
					return err
				}
			}
			if p := edge.PropertyRef; p != nil {
				if err := p.Validate(c, edge); err != nil {
					return fmt.Errorf("%s.%s: %w", edge.From.Kind, edge.ID, err)
				}
			}
			if edge.TemplateScope != nil && c.Virtual[edge.To] == nil {
				return fmt.Errorf("%s.%s: %s needs a virtual Resource definition", edge.From.Kind, edge.ID, edge.To)
			}
			if r := edge.Ordered; r != nil && r.Members != nil {
				if c.Scopes[edge.To][r.Members.Scope] == nil {
					return fmt.Errorf("%s.%s: unknown target scope %q on %s", edge.From.Kind, edge.ID, r.Members.Scope, edge.To.Kind)
				}
			}
			if m := edge.FieldMatch; m != nil && m.Domain != nil {
				if _, _, err := c.DomainEdges(edge); err != nil {
					return fmt.Errorf("%s.%s: %w", edge.From.Kind, edge.ID, err)
				}
			}
		}
	}
	return nil
}

func registerEntityNames(layers [][]manifest.Document) (map[string]schema.GroupVersionKind, error) {
	names := map[string]schema.GroupVersionKind{}
	for _, layer := range layers {
		for _, doc := range layer {
			if doc.Kind != manifest.Resource {
				continue
			}
			source, name, err := ResourceHeader(doc)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", doc.Location(), err)
			}
			if name == "" {
				continue
			}
			kind, err := source.GVK()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", doc.Location(), err)
			}
			key := strings.ToLower(name)
			if previous, ok := names[key]; ok && previous != kind {
				return nil, fmt.Errorf("%s: entity name %q belongs to both %s and %s", doc.Location(), name, previous, kind)
			}
			names[key] = kind
		}
	}
	return names, nil
}

// ForInput isolates the catalog entries enriched by discovery or local manifests.
func (c Catalog) ForInput() Catalog {
	c.Resources = maps.Clone(c.Resources)
	c.RelationsByKind = maps.Clone(c.RelationsByKind)
	c.Scopes = maps.Clone(c.Scopes)
	c.Preferred = maps.Clone(c.Preferred)
	return c
}
