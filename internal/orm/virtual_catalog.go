package orm

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const VirtualGroup = "virtual"

// The parent owns the child's identity. All named scopes and value bindings
// in a lineage are relative to its backing Kubernetes resource.
type virtualSpec struct {
	Parent         KindSpec           `yaml:"parent"`
	Scope          string             `yaml:"scope"`
	Name           string             `yaml:"name"`
	ReuseScopeRows bool               `yaml:"reuseScopeRows"`
	Joins          []virtualJoinSpec  `yaml:"joins"`
	Projection     *virtualProjection `yaml:"projection"`
}

type virtualProjection struct {
	MergeBy string          `yaml:"mergeBy"`
	Sources []RowSourceSpec `yaml:"sources"`
}

type virtualJoinSpec struct {
	Scope string `yaml:"scope"`
	On    string `yaml:"on"`
	As    string `yaml:"as"`
}

type virtualJoin struct {
	scope *RowScope
	field []string
	as    string
}

type VirtualResource struct {
	Kind, Parent, Root schema.GroupVersionKind
	Spec               virtualSpec
	file               string
	Scope              *RowScope
	name               []string
	Projection         *RowProjection
	joins              []virtualJoin
}

// Additional document fields supplied by virtual scope joins or a row projection.
func (v *VirtualResource) GeneratedProperties() map[string]string {
	if v == nil {
		return nil
	}
	fields := map[string]string{}
	if v.Projection != nil {
		fields["value"], fields["source"], fields["sourceRef"] = "string", "string", "object"
	}
	for _, join := range v.joins {
		fields[join.as] = "object"
	}
	return fields
}

// Resolve only after all catalog layers have replaced scopes, relations and
// resource definitions. A child may be declared before its parent in the tree.
func (c *Catalog) BindVirtualResources() error {
	visiting := make(map[schema.GroupVersionKind]bool)
	var bind func(*VirtualResource) error
	bind = func(v *VirtualResource) error {
		if !v.Root.Empty() {
			return nil
		}
		if visiting[v.Kind] {
			return fmt.Errorf("cycle in virtual parents at %s", v.Kind)
		}
		visiting[v.Kind] = true
		parent, err := v.Spec.Parent.GVK()
		if err != nil {
			return fmt.Errorf("virtual.parent: %w", err)
		}
		if _, ok := c.Resources[parent]; !ok {
			return fmt.Errorf("unknown virtual parent %s", parent)
		}
		v.Parent = parent
		root := parent
		var under *RowScope
		if owner := c.Virtual[parent]; owner != nil {
			if err := bind(owner); err != nil {
				return err
			}
			root, under = owner.Root, owner.Scope
		}
		scopes := c.Scopes[root]
		if (v.Spec.Scope == "") == (v.Spec.Projection == nil) {
			return fmt.Errorf("choose one of virtual.scope and virtual.projection")
		}
		if spec := v.Spec.Projection; spec != nil {
			if v.Spec.Name != "" || v.Spec.ReuseScopeRows || len(v.Spec.Joins) != 0 {
				return fmt.Errorf("a virtual projection supplies its own name and fields")
			}
			group := ProjectionSpec{Label: v.Kind.Kind, MergeBy: spec.MergeBy, Sources: spec.Sources}
			if under != nil {
				group.Under = under.Name
			}
			v.Projection, err = CompileRowProjection(group, scopes, c.RelationsByKind.ForKind(root))
			if err != nil {
				return err
			}
			v.Projection.Virtual = v
		} else {
			v.Scope = scopes[v.Spec.Scope]
			if v.Scope == nil || v.Scope.under != under {
				return fmt.Errorf("scope %q must be a direct child scope of %s", v.Spec.Scope, parent.Kind)
			}
			field := v.Spec.Name
			if field == "" {
				field = ".name"
			}
			if v.name, err = staticFieldPath(field); err != nil {
				return fmt.Errorf("virtual.name: %w", err)
			}
			aliases := make(map[string]bool)
			for _, join := range v.Spec.Joins {
				scope := scopes[join.Scope]
				if scope == nil || scope.under != under || join.As == "" || aliases[join.As] || join.On == "" {
					return fmt.Errorf("virtual join needs a sibling scope, on and a unique as field")
				}
				on, err := staticFieldPath(join.On)
				if err != nil {
					return fmt.Errorf("virtual join %s: %w", join.As, err)
				}
				aliases[join.As] = true
				v.joins = append(v.joins, virtualJoin{scope, on, join.As})
			}
		}
		v.Root = root
		delete(visiting, v.Kind)
		return nil
	}
	for _, v := range c.Virtual {
		if err := bind(v); err != nil {
			return fmt.Errorf("%s: %w", v.file, err)
		}
		id := c.ResourceForKind(v.Kind).Resource
		parent := c.DefinitionOf(v.Parent)
		for _, edge := range c.RelationsByKind[parent] {
			if edge.ID == id {
				return fmt.Errorf("%s: parent already has a relation named %q", v.file, id)
			}
			if other := edge.Children; other != nil && v.Spec.ReuseScopeRows && other.Spec.ReuseScopeRows && v.Scope == other.Scope {
				return fmt.Errorf("%s: scope %q already displays %s", v.file, v.Spec.Scope, other.Kind.Kind)
			}
		}
		c.RelationsByKind[parent] = append(c.RelationsByKind[parent], &Association{
			From: parent, To: v.Kind, ID: id, Via: "contains", Children: v,
		})
	}
	return nil
}

func (c *Catalog) VirtualKind(token string) (schema.GroupVersionKind, error) {
	token = strings.ToLower(token)
	for kind := range c.Virtual {
		resource := c.ResourceForKind(kind)
		keys := ResourceViewKeys(kind, resource)
		keys = append(keys, strings.ToLower(VersionedName(kind.Kind, kind)))
		keys = append(keys, c.Resources[kind].Aliases(kind)...)
		if slices.Contains(keys, token) {
			// An API resource may use the same short name. The catalog's normal
			// ambiguity diagnostic includes the two group-qualified spellings.
			return c.RelationIndex().Resolve(token)
		}
	}
	return schema.GroupVersionKind{}, nil
}

// A local mapping supplies names and scope for layout and indexing. Reads of
// a virtual type always expand its parent and never use this GVR as an API URL.
func (c *Catalog) VirtualMapping(kind schema.GroupVersionKind) *meta.RESTMapping {
	return &meta.RESTMapping{GroupVersionKind: kind, Resource: c.ResourceForKind(kind).WithVersion(kind.Version), Scope: c.ScopeForKind(kind)}
}
