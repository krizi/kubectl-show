package show

import (
	"context"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type queryTraversal struct {
	*queryPlan
	children     [][]int
	towardAnchor []int // zero for levels without a child on the path to the selection
	full         []bool
}

func (p *queryPlan) traversal(views map[schema.GroupVersionKind]*tableView) *queryTraversal {
	n := len(p.Kinds)
	t := &queryTraversal{p, make([][]int, n), make([]int, n), make([]bool, n)}
	for i := p.Anchor; i > 0; i = p.Parents[i-1] {
		t.towardAnchor[p.Parents[i-1]] = i
	}
	for i, kind := range p.Kinds {
		t.full[i] = p.Visible[i] && views[kind].needsObject()
	}
	for i, step := range p.Steps {
		parent, child := p.Parents[i], i+1
		t.children[parent] = append(t.children[parent], child)
		if !step.Edge.MetadataOnly {
			if t.towardAnchor[parent] == child {
				t.full[child] = t.full[child] || step.Reverse
			} else {
				t.full[parent] = t.full[parent] || !step.Reverse
			}
		}
	}
	return t
}

// Locate roots through the selected objects first. Keep complete paths so a
// shared gateway (or other intermediate) cannot mix its different parents.
func (t *queryTraversal) walk(ctx context.Context, reader *queryReader, anchors []*unstructured.Unstructured) (queryNodes, error) {
	var roots, visible queryNodes
	path := make([]*unstructured.Unstructured, len(t.Kinds))
	reasons := make([]orm.RelationPaths, len(t.Kinds))
	var ascend func(int, *unstructured.Unstructured, orm.Step) error
	ascend = func(i int, previous *unstructured.Unstructured, incoming orm.Step) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i == 0 {
			dest := &roots
			for level := 0; ; level = t.towardAnchor[level] {
				node := dest.add(&queryNode{obj: path[level], reader: reader})
				dest.via.Record(orm.IdentityOf(node.obj), reasons[level])
				if level == t.Anchor {
					return nil
				}
				dest = &node.children
			}
		}
		parent := t.Parents[i-1]
		step := t.Steps[i-1]
		step.Reverse = !step.Reverse
		objects, names, err := reader.RelatedWithNames(ctx, previous, incoming, path[i], step, t.full[parent])
		if err != nil {
			return err
		}
		for _, obj := range objects {
			reasons[i] = names[orm.IdentityOf(obj)].Reversed()
			path[parent] = obj
			if err := ascend(parent, path[i], step); err != nil {
				return err
			}
		}
		return nil
	}
	for _, anchor := range anchors {
		path[t.Anchor] = anchor
		if err := ascend(t.Anchor, nil, orm.Step{}); err != nil {
			return queryNodes{}, err
		}
	}
	for _, root := range roots.order {
		if err := t.expand(ctx, reader, 0, nil, root, &visible, nil); err != nil {
			return queryNodes{}, err
		}
	}
	return visible, nil
}

func (t *queryTraversal) expand(ctx context.Context, reader *queryReader, i int, previous *unstructured.Unstructured, node *queryNode, dest *queryNodes, via orm.RelationPaths) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.Visible[i] {
		dest.via.Record(orm.IdentityOf(node.obj), via)
		dest = &dest.add(&queryNode{obj: node.obj, reader: reader}).children
		via = nil
	}
	var incoming orm.Step
	if i > 0 {
		incoming = t.Steps[i-1]
	}
	for _, level := range t.children[i] {
		if level == t.towardAnchor[i] {
			// Only the selected descendants belong on this edge.
			for _, child := range node.children.order {
				if err := t.expand(ctx, reader, level, node.obj, child, dest, via.Then(node.children.via[orm.IdentityOf(child.obj)])); err != nil {
					return err
				}
			}
			continue
		}
		children, names, err := reader.RelatedWithNames(ctx, previous, incoming, node.obj, t.Steps[level-1], t.full[level])
		if err != nil {
			return err
		}
		for _, obj := range children {
			if err := t.expand(ctx, reader, level, node.obj, &queryNode{obj: obj}, dest, via.Then(names[orm.IdentityOf(obj)])); err != nil {
				return err
			}
		}
	}
	return nil
}
