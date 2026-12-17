package show

import (
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A qualified child view on a normal show command requests only its ownership
// chain. Other names still select views of the original resource.
func (c *Catalog) implicitVirtualTable(root schema.GroupVersionKind, selections []displaySelection) (*tableView, error) {
	kinds := []schema.GroupVersionKind{root}
	names := slices.Clone(selections)
	for i, selection := range selections {
		qualifier, name, err := selection.split()
		if err != nil {
			return nil, err
		}
		if qualifier == "" {
			names[i].name = orm.SchemaName(strings.ToLower(root.Kind), root.Group) + "/" + name
			continue
		}
		kind, err := c.VirtualKind(qualifier)
		if err != nil {
			return nil, err
		}
		v := c.Virtual[kind]
		if v == nil || c.DefinitionOf(v.Root) != c.DefinitionOf(root) {
			continue
		}
		names[i].name = orm.SchemaName(strings.ToLower(kind.Kind), kind.Group) + "/" + name
		var chain []schema.GroupVersionKind
		for ; v != nil && !slices.Contains(kinds, v.Kind); v = c.Virtual[v.Parent] {
			chain = append(chain, v.Kind)
		}
		slices.Reverse(chain)
		kinds = append(kinds, chain...)
	}
	if len(kinds) == 1 {
		return nil, nil
	}
	plan := &queryPlan{Kinds: kinds, Visible: make([]bool, len(kinds))}
	for i := range kinds {
		plan.Visible[i] = true
	}
	views, err := c.queryTables(plan, names)
	if err != nil {
		return nil, err
	}
	for _, kind := range kinds[1:] {
		parent := views[c.Virtual[kind].Parent]
		if parent == nil {
			parent = views[root] // another served version of the backing resource
		}
		parent.virtualChildren = append(parent.virtualChildren, views[kind])
	}
	return views[root], nil
}
