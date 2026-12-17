package show

import (
	"context"
	"fmt"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A view declares finite paths by relation ID. Prefixes share one level and
// an optional CRD missing from discovery prunes only its own branch.
func (c *Catalog) viewPlan(reader *queryReader, kind schema.GroupVersionKind, paths [][]string) (*queryPlan, error) {
	p := newQueryPlan(nil, kind)
	if reader != nil {
		p.Mapper, p.Mappings = reader.Mapper, reader.Mappings
	}
	type branch struct {
		parent int
		id     string
	}
	levels := make(map[branch]int)
	var kinds *orm.RelationIndex
	for _, path := range paths {
		if len(path) == 0 {
			return nil, fmt.Errorf("relationPaths contains an empty path")
		}
		parent := 0
		for _, id := range path {
			key := branch{parent, id}
			if level, exists := levels[key]; exists {
				parent = level
				continue
			}
			current, source, relation := p.Kinds[parent], p.Kinds[parent], id
			referrer, relationID, reverse := strings.Cut(id, "@")
			if reverse {
				if kinds == nil {
					kinds = c.RelationIndex()
				}
				var err error
				source, err = kinds.Resolve(referrer)
				if err != nil {
					return nil, err
				}
				relation = relationID
			}
			e, err := c.DirectRelation(source, relation)
			if err != nil {
				return nil, err
			}
			edge := *e
			edge.To = c.PreferredVersion(edge.To)
			if reverse {
				if edge.To.GroupKind() != current.GroupKind() {
					return nil, fmt.Errorf("%s.%s does not target %s", source.Kind, relation, current.Kind)
				}
				edge.To = current
			}
			step := orm.Step{Edge: &edge, Reverse: reverse}
			if reader != nil {
				if _, err := reader.Mapping(step.Target()); err != nil {
					if meta.IsNoMatchError(err) {
						break
					}
					return nil, err
				}
			}
			p.appendPath(parent, []orm.Step{step})
			parent = len(p.Kinds) - 1
			p.Visible[parent], levels[key] = true, parent
		}
	}
	return p, nil
}

type viewTree struct {
	walk  *queryTraversal
	views map[schema.GroupVersionKind]*tableView
}

func (o *tableOutput) relationView(kind schema.GroupVersionKind, resource schema.GroupResource) (*tableView, error) {
	if len(o.catalog.viewPaths) == 0 || o.reader == nil {
		return nil, nil
	}
	keys, files := o.catalog.viewsForResource(kind, resource)
	names := o.names
	if len(names) == 0 {
		names = displaySelections(o.catalog.defaultViews.ForKind(kind.GroupKind()), nil)
	}
	var paths [][]string
	for _, s := range names {
		qualifier, name, err := s.split()
		if err != nil {
			return nil, err
		}
		if s.category == manifest.View && (qualifier == "" || matchesViewKind(qualifier, keys)) {
			if file, ok := files[name]; ok {
				paths = append(paths, o.catalog.viewPaths[file.Location()]...)
			}
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	plan, err := o.catalog.viewPlan(o.reader, kind, paths)
	if err != nil {
		return nil, err
	}
	plan.showRelationNames = !o.hideRelationNames
	views, err := o.catalog.queryTables(plan, o.names)
	if err != nil {
		return nil, err
	}
	root := views[kind]
	walk := plan.traversal(views)
	root.fullObject = walk.full[0]
	root.tree = &viewTree{walk, views}
	if plan.showRelationNames || usesSelectorRows(views) {
		if o.reader.SelectorLocations == nil {
			o.reader.SelectorLocations = make(map[orm.SelectorLink][]string)
		}
	}
	return root, nil
}

func (t *viewTree) render(ctx context.Context, obj *unstructured.Unstructured, event string, reader *queryReader, showKind bool) (*treeNode, error) {
	tree, err := t.walk.walk(ctx, reader, []*unstructured.Unstructured{obj})
	if err != nil {
		return nil, err
	}
	var cells []metricCell
	node, err := tree.order[0].tableNode(ctx, t.views, nil, nil, showKind, &cells)
	if err == nil {
		node.row[eventColumn].value = orm.SingleLine(event)
		node.metrics = cells
	}
	return node, err
}
