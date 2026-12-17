package show

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jedib0t/go-pretty/v6/list"
	"github.com/krizi/kubectl-orm/internal/orm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A member's position is local to its collection and its parent. Two mounts
// with the same volume name can therefore have different mount paths.
type memberKey struct {
	path  string
	index int
}

type treeNode struct {
	metrics         []metricCell
	label           string
	row             tableRow
	present         []bool
	children        []*treeNode
	members         map[memberKey]*treeNode
	selectorFields  int
	selectorTargets map[orm.QueryIdentity][]selectorRow
}

type selectorRow struct {
	node *treeNode
	via  orm.RelationHop
}

func (t *tableView) renderNode(ctx context.Context, obj *unstructured.Unstructured, event string, reader orm.ObjectGetter) (*treeNode, error) {
	kind := obj.GetKind()
	if kind == "" {
		return nil, errors.New("Kubernetes returned an object without a kind")
	}
	name, ns := obj.GetName(), obj.GetNamespace()
	row := make(tableRow, len(t.headers))
	row[namespaceColumn].value, row[nameColumn].value = "-", "-"
	row[eventColumn].value, row[kindColumn].value = orm.SingleLine(event), orm.SingleLine(kind)
	if ns != "" {
		row[namespaceColumn].value = orm.SingleLine(ns)
	}
	if name != "" {
		row[nameColumn].value = orm.SingleLine(name)
	}
	root := &treeNode{row: row}
	if err := t.populateNode(ctx, obj, root, reader, t.showChildKind); err != nil {
		return nil, err
	}
	return root, nil
}

func (t *tableView) populateNode(ctx context.Context, obj *unstructured.Unstructured, root *treeNode, reader orm.ObjectGetter, showKind bool) error {
	if t.render != nil {
		if err := root.renderName(t.render, obj); err != nil {
			return err
		}
	}
	api, _ := reader.(*queryReader)
	measures := metricContext{object: obj, resource: obj, reader: api, now: api.renderTime()}
	var projected *orm.RowProjection
	if api != nil {
		if row := api.VirtualRows[obj]; row != nil {
			measures.resource, measures.row = row.Root, row.Data
			projected = row.Definition.Projection
		}
	}
	for i, col := range t.fields {
		var err error
		if group := col.group; group != nil {
			if i != group.fields[0] {
				continue
			}
			err = group.addToTree(ctx, obj, root, reader, t.fields, &measures)
		} else if col.metric != nil {
			err = measures.addRows(ctx, col, root)
		} else {
			err = col.addTo(root, renderContext{Resource: obj.Object, Row: obj.Object}, col.arrays, obj.GetKind() == "Pod", measures.now)
		}
		if err != nil {
			if obj.GroupVersionKind() == orm.CoreSecret {
				err = col.redactedError()
			} else if projected != nil && col.group == nil && col.metric == nil {
				err = columnError(projected, col)
			}
			identity := obj.GetName()
			if ns := obj.GetNamespace(); ns != "" {
				identity = ns + "/" + identity
			}
			return fmt.Errorf("%s %s: %w", orm.SingleLine(obj.GetKind()), orm.SingleLine(identity), err)
		}
	}
	root.metrics = append(root.metrics, measures.cells...)
	for _, edge := range t.selectorRows {
		if api == nil {
			return errors.New("selector match rows require a resource reader")
		}
		if err := api.addSelectorRows(ctx, obj, root, edge, showKind, t.relationColumn); err != nil {
			return fmt.Errorf("%s %q, relation %q: %w", obj.GetKind(), obj.GetName(), edge.ID, err)
		}
	}
	if api != nil && api.catalog != nil && len(api.catalog.renders) != 0 && len(root.members) != 0 {
		if err := api.renderVirtualLabels(ctx, obj, root); err != nil {
			return err
		}
	}
	for _, childView := range t.virtualChildren {
		if api == nil {
			return errors.New("virtual child views require a resource reader")
		}
		children, err := api.VirtualChildren(ctx, obj, t.catalog.Virtual[childView.kind])
		if err != nil {
			return err
		}
		for _, child := range children {
			node := virtualRowChild(api.VirtualRows[child], root, child.GetName())
			if showKind {
				node.row[kindColumn].value = child.GetKind()
			}
			if err := childView.populateNode(ctx, child, node, reader, showKind); err != nil {
				return err
			}
			root.metrics = append(root.metrics, node.metrics...)
		}
	}
	return nil
}

func (n *treeNode) scopeMember(trail []orm.ScopePosition, pod bool) *treeNode {
	for i, step := range trail {
		label := memberLabel(step.Path, step.Item, i == 0 && pod)
		n = n.child(memberKey{step.Path.Key, step.Index}, label, orm.MemberName(step.Item))
	}
	return n
}

// Keep the selector occurrence under its own rule. A target may legitimately
// appear under several rules even though a kind-to-kind query lists it once.
func (q *queryReader) addSelectorRows(ctx context.Context, obj *unstructured.Unstructured, root *treeNode, edge *orm.Association, showKind bool, relationColumn int) error {
	selectors, err := edge.Selectors(obj)
	if err != nil {
		return err
	}
	render := q.catalog.resourceRender(edge.To)
	full := render != nil && !metadataOnlyRender(render)
	for _, sel := range selectors {
		parent := root.scopeMember(sel.Trail, obj.GetKind() == "Pod")
		if sel.Field != "" {
			// Show a selector on the parent (for example its subject) before its rule lists.
			field := &treeNode{label: sel.Field, row: make(tableRow, len(parent.row))}
			parent.children = slices.Insert(parent.children, parent.selectorFields, field)
			parent.selectorFields++
			parent = field
		} else if len(sel.Trail) == 0 {
			parent = parent.appendLabel(edge.ID)
		}
		if sel.Unavailable != "" {
			parent.appendLabel("<unresolved: " + orm.SingleLine(sel.Unavailable) + ">")
			continue
		}
		targets, err := q.SelectorTargets(ctx, obj, edge, sel, full)
		if err != nil {
			// Keep the declared rule visible when its selector targets can't be inspected.
			if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
				parent.appendLabel("<unresolved: API unavailable while resolving " + edge.To.Kind + ">")
				continue
			}
			if apierrors.IsForbidden(err) {
				parent.appendLabel("<unresolved: access denied while resolving " + edge.To.Kind + ">")
				continue
			}
			return err
		}
		if len(targets) == 0 {
			parent.appendLabel("<no matches>")
		}
		hop := edge.Hop(sel.Location(), false)
		for _, target := range targets {
			identity := target.GetName()
			if ns := target.GetNamespace(); ns != "" {
				identity = ns + "/" + identity
			}
			child := parent.appendLabel(orm.SingleLine(edge.To.Kind + "/" + identity))
			if q.SelectorLocations != nil {
				if root.selectorTargets == nil {
					root.selectorTargets = make(map[orm.QueryIdentity][]selectorRow)
				}
				key := orm.IdentityOf(target)
				root.selectorTargets[key] = append(root.selectorTargets[key], selectorRow{child, hop})
			}
			if relationColumn > 0 {
				child.row[relationColumn].value = orm.SingleLine(hop.Label)
			}
			if render != nil {
				if err := child.renderName(render, target); err != nil {
					return err
				}
				if target.GetNamespace() != obj.GetNamespace() {
					child.row[namespaceColumn].value = orm.SingleLine(target.GetNamespace())
				}
			}
			if showKind {
				child.row[kindColumn].value = edge.To.Kind
			}
		}
	}
	return nil
}

func (m *metricContext) addRows(ctx context.Context, col treeColumn, root *treeNode) error {
	members, err := col.metric.scope.AllMembers(m.object.Object)
	if err != nil {
		return err
	}
	for _, member := range members {
		node := root.scopeMember(member.Trail, m.object.GetKind() == "Pod")
		row := member.Data
		if m.row != nil && col.metric.scope == nil {
			row = m.row
		}
		if err := m.add(ctx, col, row, &node.row[col.column]); err != nil {
			return err
		}
	}
	return nil
}

func (g *tableRowGroup) addToTree(ctx context.Context, obj *unstructured.Unstructured, root *treeNode, reader orm.ObjectGetter, fields []treeColumn, measures *metricContext) error {
	p := g.projection
	owners, err := p.Under.AllMembers(obj.Object)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		parent := root.scopeMember(owner.Trail, obj.GetKind() == "Pod")
		rows, err := p.Rows(ctx, obj, owner.Data, reader)
		if err != nil {
			if p.Under != nil {
				return fmt.Errorf("scope %q member %q: %w", p.Under.Name, orm.MemberName(owner.Data), err)
			}
			return err
		}
		for i, row := range rows {
			child := projectionChild(p, parent, orm.MemberName(row), i)
			for _, index := range g.fields {
				col := fields[index]
				if col.metric != nil {
					if err := measures.add(ctx, col, row, &child.row[col.column]); err != nil {
						return err
					}
					continue
				}
				if err := col.addTo(child, renderContext{Resource: obj.Object, Row: row}, col.arrays, false, measures.now); err != nil {
					return columnError(p, col)
				}
			}
		}
	}
	return nil
}

func columnError(p *orm.RowProjection, col treeColumn) error {
	return fmt.Errorf("row group %q: %w", p.Label, col.redactedError())
}

// JSONPath and format errors can contain the complete Secret or projected value.
func (col treeColumn) redactedError() error {
	if col.format != nil {
		return fmt.Errorf("cannot format column %q as %s", col.header, col.format.family)
	}
	return fmt.Errorf("cannot render column %q", col.header)
}

func (c treeColumn) addTo(parent *treeNode, data renderContext, arrays []orm.CollectionPath, podRoot bool, now time.Time) error {
	if len(arrays) == 0 {
		if c.column < 0 || (parent.present != nil && parent.present[c.column]) {
			return nil
		}
		value, found, err := c.value(data.Row, now)
		if err != nil {
			return err
		}
		data.Value = value.value
		if err := data.apply(c.render, &value); err != nil {
			return err
		}
		parent.row[c.column] = value
		if c.column == nameColumn {
			parent.label = value.value
		}
		if c.alternatives && found {
			// Empty strings and the literal "<none>" are present values too.
			if parent.present == nil {
				parent.present = make([]bool, len(parent.row))
			}
			parent.present[c.column] = true
		}
		return nil
	}

	path := arrays[0]
	last := len(path.Fields) - 1
	data.Parent, _ = orm.FieldAt(data.Row, path.Fields[:last]).(map[string]any)
	data.Collection = path.Fields[last]
	items, _ := data.Parent[data.Collection].([]any)
	var statusByName map[string]any
	if specPath, ok := podStatusSpec[path.Key]; podRoot && ok {
		// Status order can differ from spec, and Pending containers may have no status.
		if containers, _ := orm.FieldAt(data.Row, specPath.Fields).([]any); len(containers) > 0 {
			statusByName = make(map[string]any, len(items))
			for _, status := range items {
				statusByName[orm.MemberName(status)] = status
			}
			items = containers
		}
		path = specPath
	}
	for i, item := range items {
		name := orm.MemberName(item)
		child := parent.child(memberKey{path.Key, i}, memberLabel(path, item, podRoot), name)
		if statusByName != nil {
			item = statusByName[name]
		}
		data.Row, data.Index = item, i
		if err := c.addTo(child, data, arrays[1:], false, now); err != nil {
			return err
		}
	}
	return nil
}

var podStatusSpec = map[string]orm.CollectionPath{
	orm.Collection("status", "containerStatuses").Key:          orm.Collection("spec", "containers"),
	orm.Collection("status", "initContainerStatuses").Key:      orm.Collection("spec", "initContainers"),
	orm.Collection("status", "ephemeralContainerStatuses").Key: orm.Collection("spec", "ephemeralContainers"),
}

func memberLabel(path orm.CollectionPath, item any, podRoot bool) string {
	label := collectionLabel(path.Fields[len(path.Fields)-1])
	if podRoot && label == "Init container" {
		if obj, ok := item.(map[string]any); ok && obj["restartPolicy"] == "Always" {
			return "Sidecar"
		}
	}
	return label
}

func collectionLabel(field string) string {
	switch field {
	case "containers", "containerStatuses":
		return "Container"
	case "initContainers", "initContainerStatuses":
		return "Init container"
	case "ephemeralContainers", "ephemeralContainerStatuses":
		return "Ephemeral container"
	case "volumeMounts":
		return "Mount"
	case "volumes":
		return "Volume"
	}
	return field
}

func (n *treeNode) child(key memberKey, label, name string) *treeNode {
	if node := n.members[key]; node != nil {
		return node
	}
	if n.members == nil {
		n.members = make(map[memberKey]*treeNode)
	}
	node := n.appendChild(label, name, key.index)
	n.members[key] = node
	return node
}

func (n *treeNode) appendChild(label, name string, index int) *treeNode {
	if name == "" {
		label += "[" + strconv.Itoa(index) + "]"
	} else {
		label += " " + orm.SingleLine(name)
	}
	return n.appendLabel(label)
}

func (n *treeNode) appendLabel(label string) *treeNode {
	node := &treeNode{label: label, row: make(tableRow, len(n.row))}
	n.children = append(n.children, node)
	return node
}

var branchStyle = list.Style{
	CharItemSingle:   "└──",
	CharItemTop:      "├──",
	CharItemFirst:    "├──",
	CharItemMiddle:   "├──",
	CharItemBottom:   "└──",
	CharItemVertical: "│   ",
	CharNewline:      "\n",
}

func (n *treeNode) appendRows(rows *[]tableRow) {
	n.appendRowsAt(rows, nameColumn)
}

func (n *treeNode) appendRowsAt(rows *[]tableRow, labelColumn int) {
	*rows = append(*rows, n.row)
	if len(n.children) == 0 {
		return
	}

	names := list.NewWriter()
	names.SetStyle(branchStyle)
	firstChild := len(*rows)
	n.appendChildren(rows, names)

	// Each single-line label was appended alongside its row, in the same order.
	lines := names.Render()
	for _, row := range (*rows)[firstChild:] {
		row[labelColumn].value, lines, _ = strings.Cut(lines, "\n")
	}
}

func (n *treeNode) appendChildren(rows *[]tableRow, names list.Writer) {
	for _, child := range n.children {
		*rows = append(*rows, child.row)
		names.AppendItem(child.label)
		if len(child.children) > 0 {
			names.Indent()
			child.appendChildren(rows, names)
			names.UnIndent()
		}
	}
}
