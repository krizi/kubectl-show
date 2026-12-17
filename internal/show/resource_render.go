package show

import (
	"context"
	"fmt"
	"slices"
	"text/template"
	"text/template/parse"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (c *Catalog) resourceRender(kind schema.GroupVersionKind) *template.Template {
	if render := c.renders[kind]; render != nil {
		return render
	}
	return c.renders[c.DefinitionOf(kind)]
}

// Styling a metadata field needs the same API permissions and payload as reading
// it directly. Expressions that change the dot or inspect the object need more.
func metadataOnlyRender(render *template.Template) bool {
	return checkRenderNodes(render.Root, func(node parse.Node) bool {
		switch n := node.(type) {
		case *parse.FieldNode:
			if len(n.Ident) == 1 {
				return n.Ident[0] == "Color" || n.Ident[0] == "Value"
			}
			return n.Ident[0] == "Resource" && slices.Contains([]string{"apiVersion", "kind", "metadata"}, n.Ident[1])
		case *parse.ListNode, *parse.IfNode, *parse.ActionNode, *parse.PipeNode, *parse.CommandNode,
			*parse.TextNode, *parse.IdentifierNode, *parse.StringNode, *parse.BoolNode, *parse.NumberNode, *parse.NilNode:
			return true
		default:
			return false
		}
	})
}

func (n *treeNode) renderName(render *template.Template, obj *unstructured.Unstructured) error {
	data := renderContext{Resource: obj.Object, Row: obj.Object, Value: obj.GetName()}
	if err := data.apply(render, &n.row[nameColumn]); err != nil {
		// Execution errors can include the value of a Secret or projected Env row.
		return fmt.Errorf("cannot apply spec.render to %s %s", obj.GroupVersionKind().GroupKind(), orm.SingleLine(obj.GetName()))
	}
	n.label = n.row[nameColumn].value
	return nil
}

// A field view can create scope rows without explicitly selecting the virtual
// kind. Apply its renderer to existing rows using the same objects as queries.
func (q *queryReader) renderVirtualLabels(ctx context.Context, obj *unstructured.Unstructured, root *treeNode) error {
	parent := q.catalog.DefinitionOf(obj.GroupVersionKind())
	for kind, render := range q.catalog.renders {
		var path []*orm.VirtualResource
		for v := q.catalog.Virtual[kind]; v != nil; v = q.catalog.Virtual[v.Parent] {
			path = append(path, v)
			if q.catalog.DefinitionOf(v.Parent) == parent {
				slices.Reverse(path)
				if err := q.renderVirtualPath(ctx, obj, root, path, render); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

func (q *queryReader) renderVirtualPath(ctx context.Context, parent *unstructured.Unstructured, node *treeNode, path []*orm.VirtualResource, render *template.Template) error {
	if len(path) == 0 {
		return node.renderName(render, parent)
	}
	v := path[0]
	// A nested field column places its row beneath physical scope members,
	// even when an intermediate virtual kind has a separate display row.
	scopeRows := v.Scope != nil && (v.Spec.ReuseScopeRows || len(path) > 1)
	if scopeRows {
		if !node.containsScope(v.Scope) {
			return nil
		}
	} else if node.members[virtualTreeKey(v, 0)] == nil {
		return nil
	}
	children, err := q.VirtualChildren(ctx, parent, v)
	if err != nil {
		return err
	}
	for _, child := range children {
		row := q.VirtualRows[child]
		existing := node.members[virtualTreeKey(v, row.Index)]
		if scopeRows {
			existing = node
			for _, position := range row.Trail {
				existing = existing.members[memberKey{position.Path.Key, position.Index}]
				if existing == nil {
					break
				}
			}
		}
		if existing != nil {
			if err := q.renderVirtualPath(ctx, child, existing, path[1:], render); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *treeNode) containsScope(scope *orm.RowScope) bool {
	for _, sequence := range scope.Paths {
		for key := range n.members {
			if key.path == sequence[0].Key {
				return true
			}
		}
	}
	return false
}

func (c *Catalog) addResourceRender(from schema.GroupVersionKind, expression, source string) error {
	render, err := parseRender(from.String(), expression, c.units.colors)
	if err != nil {
		return fmt.Errorf("%s: spec.render: %w", source, err)
	}
	if c.renders == nil {
		c.renders = make(map[schema.GroupVersionKind]*template.Template)
	}
	c.renders[from] = render

	return nil
}
