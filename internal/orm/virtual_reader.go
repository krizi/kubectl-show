package orm

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type VirtualRow struct {
	Definition   *VirtualResource
	Parent, Root *unstructured.Unstructured
	Data         map[string]any
	Trail        []ScopePosition
	Index        int
}

type virtualExpansion struct {
	parent QueryIdentity
	kind   schema.GroupVersionKind
}

func (q *Reader) ReleaseVirtualRows() {
	clear(q.VirtualRows)
	clear(q.expansions)
	for scope := range q.lists {
		if q.Catalog.Virtual[scope.kind] != nil {
			delete(q.lists, scope)
		}
	}
	for key := range q.indexes {
		if q.Catalog.Virtual[key.kind] != nil {
			delete(q.indexes, key)
		}
	}
}

// Expand one owner at a time so a named Pod or a label selector bounds the
// work in either query direction. A reverse lookup anchored on a real source
// object can enumerate possible owners through selectedVirtual instead.
func (q *Reader) VirtualChildren(ctx context.Context, parent *unstructured.Unstructured, v *VirtualResource) ([]*unstructured.Unstructured, error) {
	key := virtualExpansion{IdentityOf(parent), v.Kind}
	if children, ok := q.expansions[key]; ok {
		return children, nil
	}
	root, data := q.backingRow(parent)
	members, err := v.members(ctx, root, data, q)
	if err != nil {
		return nil, fmt.Errorf("%s of %s %s/%s: %w", v.Kind.Kind, parent.GetKind(), parent.GetNamespace(), parent.GetName(), err)
	}
	if q.VirtualRows == nil {
		q.VirtualRows = make(map[*unstructured.Unstructured]*VirtualRow)
		q.expansions = make(map[virtualExpansion][]*unstructured.Unstructured)
	}
	children := make([]*unstructured.Unstructured, 0, len(members))
	names := make(map[string]bool)
	for i, member := range members {
		row, ok := member.Data.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s under %s/%s: expected an object at index %d", v.Kind.Kind, parent.GetKind(), parent.GetName(), i)
		}
		name := MemberName(row)
		if v.Scope != nil {
			name, _ = FieldAt(row, v.name).(string)
		}
		if name == "" || names[name] {
			return nil, &entityValueError{message: fmt.Sprintf("%s under %s/%s needs unique nonempty names, got %q", v.Kind.Kind, parent.GetKind(), parent.GetName(), name)}
		}
		names[name] = true
		obj := &unstructured.Unstructured{Object: maps.Clone(row)}
		// Synthetic metadata must never modify the underlying collection item.
		metadata, _ := row["metadata"].(map[string]any)
		obj.Object["metadata"] = map[string]any{}
		if metadata != nil {
			obj.Object["metadata"] = maps.Clone(metadata)
		}
		obj.SetGroupVersionKind(v.Kind)
		obj.SetNamespace(parent.GetNamespace())
		obj.SetName(name)
		uid := sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q/%q/%q/%q", parent.GroupVersionKind().String(),
			parent.GetNamespace(), parent.GetName(), parent.GetUID(), v.Kind.String(), name)))
		obj.SetUID(types.UID(fmt.Sprintf("%x", uid)))
		q.VirtualRows[obj] = &VirtualRow{v, parent, root, row, member.Trail, i}
		children = append(children, obj)
	}
	q.expansions[key] = children
	return children, nil
}

func (q *Reader) backingRow(obj *unstructured.Unstructured) (*unstructured.Unstructured, map[string]any) {
	if row := q.VirtualRows[obj]; row != nil {
		return row.Root, row.Data
	}
	return obj, obj.Object
}

// Index the declared bindings before resolving projected values. Looking up
// one Secret must not require reading unrelated containers' imports.
func (p *RowProjection) possibleSources(q *Reader, owner *unstructured.Unstructured, kind schema.GroupVersionKind, resource schema.GroupResource) ([]RelationTarget, error) {
	root, data := q.backingRow(owner)
	var refs []RelationTarget
	for _, source := range p.sources {
		members, err := source.members(data)
		if err != nil {
			return nil, err
		}
		for _, value := range source.values {
			for _, edge := range value.edges {
				if edge.To.GroupKind() != kind.GroupKind() {
					continue
				}
				for _, member := range members {
					if value.when != nil && FieldAt(member.Data, value.when) == nil {
						continue
					}
					ref, found, err := edge.BindingAt(root.Object, member.Data, false)
					if err != nil {
						return nil, err
					}
					if found && (ref.resource == "" || ref.resource == resource.Resource) {
						refs = append(refs, ref.RelationTarget)
					}
				}
			}
		}
	}
	return refs, nil
}

func (v *VirtualResource) members(ctx context.Context, root *unstructured.Unstructured, owner map[string]any, reader ObjectGetter) ([]scopeMember, error) {
	if v.Projection != nil {
		rows, err := v.Projection.Rows(ctx, root, owner, reader)
		if err != nil {
			return nil, err
		}
		members := make([]scopeMember, 0, len(rows))
		for _, row := range rows {
			members = append(members, scopeMember{Data: row})
		}
		return members, nil
	}
	members, err := v.Scope.members(owner)
	if err != nil {
		return nil, err
	}
	for _, join := range v.joins {
		others, err := join.scope.members(owner)
		if err != nil {
			return nil, err
		}
		byName := make(map[string]any, len(others))
		for _, other := range others {
			if name, ok := FieldAt(other.Data, join.field).(string); ok && name != "" {
				if _, seen := byName[name]; seen {
					return nil, fmt.Errorf("virtual join %q has duplicate key %q", join.as, name)
				}
				byName[name] = other.Data
			}
		}
		for i := range members {
			name, _ := FieldAt(members[i].Data, v.name).(string)
			if match, found := byName[name]; found {
				item, ok := members[i].Data.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("virtual join %q needs object members in scope %q", join.as, v.Scope.Name)
				}
				row := maps.Clone(item)
				row[join.as] = match
				members[i].Data = row
			}
		}
	}
	return members, nil
}

func (q *Reader) selectedVirtual(ctx context.Context, v *VirtualResource, namespace string) ([]*unstructured.Unstructured, error) {
	scope := listCacheKey{ResourceScope: ResourceScope{v.Kind, namespace}}
	if cached, ok := q.lists[scope]; ok {
		return cached.objects, nil
	}
	owners, err := q.Selected(ctx, q.virtualParentKind(v), namespace, true, metav1.ListOptions{Limit: q.ChunkSize})
	if err != nil {
		return nil, err
	}
	var objects []*unstructured.Unstructured
	for _, owner := range owners {
		items, err := q.VirtualChildren(ctx, owner, v)
		if err != nil {
			return nil, err
		}
		objects = append(objects, items...)
	}
	q.lists[scope] = queryCollection{objects: objects, full: true}
	return objects, nil
}

// A catalog definition can describe several API versions. Match a parent
// already bound in the query, falling back to the server's preferred version.
func (q *Reader) virtualParentKind(v *VirtualResource) schema.GroupVersionKind {
	parent := v.Parent
	if q.Mappings[parent] != nil || q.Catalog.Virtual[parent] != nil {
		return parent
	}
	base := q.Catalog.DefinitionOf(parent)
	preferred := q.Catalog.Preferred[parent.GroupKind()]
	if q.Mappings[preferred] != nil && q.Catalog.DefinitionOf(preferred) == base {
		return preferred
	}
	var bound schema.GroupVersionKind
	for kind := range q.Mappings {
		if q.Catalog.DefinitionOf(kind) == base && (bound.Empty() || kind.Version < bound.Version) {
			bound = kind
		}
	}
	if !bound.Empty() {
		return bound
	}
	if q.Catalog.DefinitionOf(preferred) == base {
		return preferred
	}
	return parent
}
