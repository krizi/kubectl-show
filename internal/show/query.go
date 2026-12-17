package show

import (
	"context"
	"fmt"
	"io"
	"maps"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type querySelection struct {
	plans   []*queryPlan
	links   map[schema.GroupVersionKind]inferredLink
	named   map[schema.GroupVersionKind]orm.Step
	targets []target
	scope   string
}

// Plan explicit paths before reading their objects. An overview discovers
// its visible levels from the objects it can actually reach.
func (o *Options) showQuery(ctx context.Context, w io.Writer, base *queryReader, targets []target, defaultNS string) error {
	if len(targets) == 0 {
		return fmt.Errorf("a relation tree needs a resource kind to select")
	}
	selections := o.groupQueryTargets(base, targets, defaultNS)
	if o.AllRelations {
		return o.showAllRelations(ctx, w, base, selections)
	}
	c := base.catalog
	layout := &queryPlan{Mapper: base.Mapper, Mappings: make(map[schema.GroupVersionKind]*meta.RESTMapping), showRelationNames: o.ShowRelationNames}
	for _, selection := range selections {
		kind := selection.targets[0].mapping.GroupVersionKind
		if len(o.Relations) > 0 {
			if err := selection.planRelations(c, base.Mapper, kind, o.Relations); err != nil {
				return err
			}
		} else {
			plan, err := c.planQuery(base.Mapper, kind, o.Query)
			if err != nil {
				return err
			}
			selection.plans = []*queryPlan{plan}
		}
		for _, plan := range selection.plans {
			layout.Kinds = append(layout.Kinds, plan.Kinds...)
			layout.Visible = append(layout.Visible, plan.Visible...)
			maps.Copy(layout.Mappings, plan.Mappings)
		}
	}

	views, err := c.queryTables(layout, displaySelections(o.Views, o.Columns))
	if err != nil {
		return err
	}
	for _, selection := range selections {
		selection.filterSelectorRows(views)
	}
	explain := o.ShowRelationNames || usesSelectorRows(views)
	readers := make(map[string]*queryReader)
	var forest queryNodes
	for _, selection := range selections {
		reader := readers[selection.scope]
		if reader == nil {
			reader = base.forNamespace(selection.scope, layout.Mappings)
			if explain {
				reader.SelectorLocations = make(map[orm.SelectorLink][]string)
			}
			readers[selection.scope] = reader
		}
		var walks []*queryTraversal
		full := false
		for _, plan := range selection.plans {
			walk := plan.traversal(views)
			walks = append(walks, walk)
			full = full || walk.full[plan.Anchor]
		}
		anchors, err := o.queryAnchors(ctx, reader, selection, full)
		if err != nil {
			return err
		}
		var branches queryNodes
		for _, walk := range walks {
			roots, err := walk.walk(ctx, reader, anchors)
			if err != nil {
				return err
			}
			if selection.links == nil {
				forest.merge(roots)
			} else {
				branches.merge(roots)
			}
		}
		if selection.links != nil {
			forest.merge(branches.hierarchy(selection.links))
		}
	}
	return writeQuery(ctx, w, &forest, views, o.tableOptions(w), base.metrics)
}

func (o *Options) groupQueryTargets(base *queryReader, targets []target, defaultNS string) []*querySelection {
	var selections []*querySelection
	type resourceScope struct {
		kind      schema.GroupVersionKind
		namespace string
	}
	byScope := make(map[resourceScope]*querySelection)
	for _, t := range targets {
		ns := t.namespace
		if base.Local != nil || ns == "" && !o.AllNamespaces {
			ns = defaultNS // a cluster-scoped anchor may lead back to namespaced objects
		}
		key := resourceScope{t.mapping.GroupVersionKind, ns}
		selection := byScope[key]
		if selection == nil {
			selection = &querySelection{scope: ns}
			selections = append(selections, selection)
			byScope[key] = selection
		}
		selection.targets = append(selection.targets, t)
	}
	return selections
}

func (base *queryReader) forNamespace(ns string, mappings map[schema.GroupVersionKind]*meta.RESTMapping) *queryReader {
	reader := newQueryReader(base.Client, base.Metadata, base.Mapper, mappings, base.ChunkSize, ns)
	reader.Local, reader.metrics = base.Local, base.metrics
	reader.useCatalog(base.catalog)
	return reader
}

func (o *Options) queryAnchors(ctx context.Context, reader *queryReader, selection *querySelection, full bool) ([]*unstructured.Unstructured, error) {
	var anchors []*unstructured.Unstructured
	full = full || o.SortBy != "" && !orm.MetadataField(o.SortBy)
	fullForNamed, err := o.namedFieldsNeedObject(full)
	if err != nil {
		return nil, err
	}
	opts := metav1.ListOptions{LabelSelector: o.Selector, FieldSelector: o.FieldSelector, Limit: orm.PageSize}
	for _, t := range selection.targets {
		kind := t.mapping.GroupVersionKind
		if t.name == "" {
			items, err := reader.Selected(ctx, kind, t.namespace, full, opts)
			if err != nil {
				return nil, err
			}
			anchors = append(anchors, items...)
			continue
		}
		_, err := o.visitNamed(ctx, reader, t, fullForNamed, func(obj *unstructured.Unstructured) error {
			anchors = append(anchors, obj)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if o.SortBy != "" {
		if err := sortObjects(anchors, o.SortBy); err != nil {
			return nil, err
		}
	}
	return anchors, nil
}

type queryNode struct {
	obj      *unstructured.Unstructured
	reader   *queryReader
	children queryNodes
}

// Nodes maintain API/anchor sort order and deduplicate identities per parent.
type queryNodes struct {
	order []*queryNode
	byID  map[orm.QueryIdentity]*queryNode
	via   orm.RelationNames
}

func (s *queryNodes) add(node *queryNode) *queryNode {
	key := orm.IdentityOf(node.obj)
	if existing := s.byID[key]; existing != nil {
		return existing
	}
	if s.byID == nil {
		s.byID = make(map[orm.QueryIdentity]*queryNode)
	}
	s.byID[key] = node
	s.order = append(s.order, node)
	return node
}

func (dest *queryNodes) merge(sources queryNodes) {
	for _, source := range sources.order {
		node := dest.add(&queryNode{obj: source.obj, reader: source.reader})
		key := orm.IdentityOf(node.obj)
		dest.via.Record(key, sources.via[key])
		node.children.merge(source.children)
	}
}

func writeQuery(ctx context.Context, w io.Writer, roots *queryNodes, views map[schema.GroupVersionKind]*tableView, opts tableOptions, metrics *metricRun) error {
	if len(roots.order) == 0 {
		return nil
	}
	layout := views[roots.order[0].obj.GroupVersionKind()]
	printer := tablePrinter{
		headers: layout.headers, showKind: opts.showKind || layout.identity.kind, hideNamespace: !layout.identity.showNamespace(),
		noHeaders: opts.noHeaders, colors: opts.colors,
	}
	var rows []tableRow
	var cells []metricCell
	for _, root := range roots.order {
		node, err := root.tableNode(ctx, views, nil, nil, printer.showKind, &cells)
		if err != nil {
			return err
		}
		node.appendRows(&rows)
	}
	if err := metrics.fill(ctx, cells); err != nil {
		return err
	}
	return printer.write(w, rows)
}

func (n *queryNode) tableNode(ctx context.Context, views map[schema.GroupVersionKind]*tableView, parent *queryNode, parentTree *treeNode, showKind bool, cells *[]metricCell) (*treeNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v := views[n.obj.GroupVersionKind()]
	obj := n.obj
	var node *treeNode
	if parentTree != nil {
		if row := n.reader.VirtualRows[obj]; row != nil && orm.IdentityOf(row.Parent) == orm.IdentityOf(parent.obj) {
			node = virtualRowChild(row, parentTree, obj.GetName())
		}
	}
	if node == nil {
		var err error
		node, err = v.renderNode(ctx, obj, "", n.reader)
		if err != nil {
			return nil, err
		}
		if parentTree != nil {
			parentTree.children = append(parentTree.children, node)
		}
	} else if err := v.populateNode(ctx, obj, node, n.reader, showKind); err != nil {
		return nil, err
	}
	if v.render == nil && !v.nameRendered {
		node.label = orm.SingleLine(obj.GetKind() + "/" + obj.GetName())
		node.row[nameColumn].value = node.label
	}
	*cells = append(*cells, node.metrics...)
	if showKind {
		if node.row[kindColumn].value == "" {
			node.row[kindColumn].value = orm.SingleLine(obj.GetKind())
		}
	} else {
		node.row[kindColumn].value = ""
	}
	if parent != nil && obj.GetNamespace() == parent.obj.GetNamespace() {
		node.row[namespaceColumn].value = ""
	}
	for _, child := range n.children.order {
		if err := n.addTableChild(ctx, views, child, node, showKind, cells); err != nil {
			return nil, err
		}
	}
	return node, nil
}

// Hydrate the selector rows already present in the view with the related
// object's columns and descendants. Other paths to that object stay independent.
func (n *queryNode) addTableChild(ctx context.Context, views map[schema.GroupVersionKind]*tableView, child *queryNode, parent *treeNode, showKind bool, cells *[]metricCell) error {
	key := orm.IdentityOf(child.obj)
	view := views[child.obj.GroupVersionKind()]
	paths := n.children.via[key]
	var other orm.RelationPaths
	for _, path := range paths {
		placed := false
		if len(path) == 1 && !path[0].Reverse {
			for _, slot := range parent.selectorTargets[key] {
				if slot.via.ID != path[0].ID || path[0].Location != "" && slot.via.Location != path[0].Location {
					continue
				}
				row, err := child.tableNode(ctx, views, n, nil, showKind, cells)
				if err != nil {
					return err
				}
				if view.render == nil && !view.nameRendered {
					row.label = slot.node.label
				}
				if view.relationColumn > 0 {
					row.row[view.relationColumn].value = orm.SingleLine(slot.via.Label)
				}
				*slot.node = *row
				placed = true
			}
		}
		if !placed {
			other = append(other, path)
		}
	}
	if len(paths) != 0 && len(other) == 0 {
		return nil
	}
	row, err := child.tableNode(ctx, views, n, parent, showKind, cells)
	if err == nil && view.relationColumn > 0 {
		row.row[view.relationColumn].value = other.String()
	}
	return err
}
