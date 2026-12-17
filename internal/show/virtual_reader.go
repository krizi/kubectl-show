package show

import (
	"github.com/krizi/kubectl-orm/internal/orm"
)

func virtualRowChild(v *orm.VirtualRow, parent *treeNode, name string) *treeNode {
	if p := v.Definition.Projection; p != nil {
		return projectionChild(p, parent, name, v.Index)
	}
	if v.Definition.Spec.ReuseScopeRows {
		last := len(v.Trail) - 1
		step := v.Trail[last]
		pod := v.Parent.GetKind() == "Pod"
		owner := parent.scopeMember(v.Trail[:last], pod)
		return owner.child(memberKey{step.Path.Key, step.Index}, memberLabel(step.Path, step.Item, pod && last == 0), name)
	}
	return parent.child(virtualTreeKey(v.Definition, v.Index), v.Definition.Kind.Kind, name)
}

func projectionChild(p *orm.RowProjection, parent *treeNode, name string, index int) *treeNode {
	if p.Virtual != nil {
		return parent.child(virtualTreeKey(p.Virtual, index), p.Label, name)
	}
	return parent.appendChild(p.Label, name, index)
}

func virtualTreeKey(v *orm.VirtualResource, index int) memberKey {
	if v.Projection != nil {
		return memberKey{"projection:" + v.Kind.String(), index}
	}
	return memberKey{"virtual:" + v.Kind.String(), index}
}
