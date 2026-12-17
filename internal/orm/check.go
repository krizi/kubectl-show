package orm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ErrBrokenReferences identifies CI findings separately from invalid input or
// a required check the supplied snapshot cannot perform.
var ErrBrokenReferences = errors.New("reference check failed")

type expectedRef struct {
	boundReference
	reciprocal        *reciprocalBinding
	matched           *unstructured.Unstructured
	kind              schema.GroupVersionKind
	relation, field   string
	scoped, unmatched bool
	volumeItem        bool
	finding, detail   string
	members           []requiredMember
}

type requiredMember struct {
	rule  *targetCollection
	field string
	value any
}

// ReferenceFinding describes a checked association or a diagnostic about an object mapping.
type ReferenceFinding struct {
	Status, File                    string
	Source, Relation, Target, Field string
	Detail                          string
}

// ValidateReferences visits findings in stable object order, including known and derived targets.
func (s *Snapshot) ValidateReferences(ctx context.Context, report func(ReferenceFinding)) error {
	if s.Local == nil {
		return errors.New("check requires manifest input")
	}
	incoming := map[string]string{}
	entityIDs := map[string]string{}
	reportValueError := func(obj *unstructured.Unstructured, err error) bool {
		var valueErr *entityValueError
		if !errors.As(err, &valueErr) {
			return false
		}
		where := "virtual projection"
		status := "INVALID"
		if obj != nil {
			label, file := s.Location(obj)
			where = file + " " + label
			if s.origins[CacheKey(obj)].Description != "" && valueErr.missing {
				status = "UNCHECKED"
			}
		}
		report(ReferenceFinding{Status: status, Detail: where + ": " + err.Error()})
		return true
	}
	objects := s.orderedObjects()
	if s.Namespace != "" && !slices.ContainsFunc(objects, func(obj *unstructured.Unstructured) bool {
		return obj.GetNamespace() == s.Namespace && s.files[CacheKey(obj)] != ""
	}) {
		return fmt.Errorf("no input manifests in the selected namespace %q", s.Namespace)
	}
	for _, kind := range s.Catalog.sortedMappedVirtuals() {
		if err := ctx.Err(); err != nil {
			return err
		}
		items, err := s.Objects(ctx, kind)
		if err != nil {
			if reportValueError(nil, err) {
				continue
			}
			return err
		}
		objects = append(objects, items...)
	}
	for _, obj := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		gvk := obj.GroupVersionKind()
		if s.Namespace != "" && obj.GetNamespace() != "" && obj.GetNamespace() != s.Namespace {
			continue
		}
		if !s.mapped[gvk] && s.origins[CacheKey(obj)].Description == "" {
			report(ReferenceFinding{Status: "UNCHECKED", Detail: fmt.Sprintf("%s: no Resource mapping for %s", Label(obj), gvk)})
		}
		label, file := s.Location(obj)
		rec, err := s.Record(obj)
		if err != nil {
			if reportValueError(obj, err) {
				continue
			}
			return err
		}
		if prev, ok := entityIDs[rec.Key]; ok {
			report(ReferenceFinding{Status: "INVALID", Detail: fmt.Sprintf("duplicate entity id for %s and %s", prev, label)})
		} else {
			entityIDs[rec.Key] = label
		}
		refs, err := s.expectations(ctx, obj, nil)
		if err != nil {
			if reportValueError(obj, err) {
				continue
			}
			return fmt.Errorf("%s: %w", label, err)
		}
		distinct := map[string]map[string]bool{}
		for _, ref := range refs {
			result, err := s.assessReference(ctx, obj, ref)
			if err != nil {
				return err
			}
			if distinct[ref.relation] == nil {
				distinct[ref.relation] = map[string]bool{}
			}
			id := ref.kind.GroupKind().String() + "/" + result.target.Namespace + "/" + result.target.Name
			if ref.matched != nil {
				id = ObjectKey(ref.matched)
			}
			distinct[ref.relation][id] = true
			report(ReferenceFinding{Status: result.status, File: file, Source: label, Relation: ref.relation,
				Target: result.target.Label(), Field: ref.field, Detail: strings.TrimSpace(result.detail + " " + result.origin)})

		}
		for _, edge := range s.Catalog.RelationsByKind.ForKind(gvk) {
			if edge.Cardinality == "" || edge.Cardinality == "many-to-many" {
				continue
			}
			ids := distinct[edge.ID]
			if len(ids) == 0 && edge.Reciprocal.required(obj) {
				report(ReferenceFinding{Status: "INVALID", Detail: fmt.Sprintf("%s %s.%s: missing %s for %s", file, label, edge.ID, strings.Join(edge.fields, ", "), edge.Reciprocal.condition.value)})
			}
			if edge.Via == "controllerOwner" || (edge.ormOnly() && edge.PropertyRef == nil) || edge.Via == "labelSelector" || edge.FieldMatch != nil || edge.Ordered != nil {
				step := Step{Edge: edge}
				route := []Step{step}
				if edge.Via == "relationPath" {
					var err error
					route, err = s.Associations().Expand(step)
					if err != nil {
						return err
					}
				}
				found, err := s.followORM(ctx, obj, route)
				if err != nil {
					return err
				}
				ids = map[string]bool{}
				for _, other := range found {
					ids[ObjectKey(other)] = true
				}
			}
			if (Step{Edge: edge}).ToOne() && len(ids) > 1 {
				report(ReferenceFinding{Status: "INVALID", Detail: fmt.Sprintf("%s.%s violates %s (%d targets)", Label(obj), edge.ID, edge.Cardinality, len(ids))})
			}
			if edge.Cardinality == "one-to-one" || edge.Cardinality == "one-to-many" {
				for id := range ids {
					key := gvk.GroupKind().String() + "|" + edge.ID + "|" + id
					if prev := incoming[key]; prev != "" && prev != label {
						report(ReferenceFinding{Status: "INVALID", Detail: fmt.Sprintf("%s.%s and %s share %s (%s)", label, edge.ID, prev, id, edge.Cardinality)})
					}
					incoming[key] = label
				}
			}
		}
	}
	return nil
}

type referenceResult struct {
	target                 ObjectID
	status, detail, origin string
}

// Both CI and query views evaluate the declared field even when its target is absent.
func (s *Snapshot) assessReference(ctx context.Context, obj *unstructured.Unstructured, ref expectedRef) (referenceResult, error) {
	ns, valid := ref.targetNamespace(&meta.RESTMapping{Scope: s.Catalog.ScopeForKind(ref.kind)}, obj.GetNamespace())
	result := referenceResult{target: ObjectID{KindSpec{ref.kind.GroupVersion().String(), ref.kind.Kind}, ns, ref.Name}, status: "OK"}
	if ref.finding != "" && ref.finding != "MISSING" {
		result.status, result.detail = ref.finding, ref.detail
		return result, nil
	}
	if !valid {
		result.status, result.detail = "INVALID", "invalid namespace for target scope"
		return result, nil
	}
	to := ref.matched
	if to == nil && ref.finding != "MISSING" {
		to = s.lookup(ref.kind, ns, ref.Name)
		if s.Local == nil && ns != "*" {
			var err error
			to, err = s.Get(ctx, ref.kind, ns, ref.Name, ref.Keyed || len(ref.members) != 0)
			if err != nil && !apierrors.IsNotFound(err) {
				return result, err
			}
		}
	}
	if to == nil {
		result.status, result.detail = "MISSING", ref.detail
		if ref.Optional {
			result.status = "OPTIONAL"
		} else {
			for _, rule := range s.policy.AllowMissing {
				if rule.From == idOf(obj) && rule.To == result.target && (rule.Relation == ref.relation || rule.Relation == AssociationName(ref.relation)) {
					result.status, result.detail = "ALLOWED", rule.Reason
					break
				}
			}
		}
		return result, nil
	}
	result.origin = s.origins[CacheKey(to)].Description
	if row := s.VirtualRows[to]; row != nil {
		result.origin = "embedded in " + Label(row.Parent)
	}
	if result.origin == "" {
		result.origin = "manifest"
		if s.Local == nil {
			result.origin = "cluster"
		}
	}
	if ref.unmatched {
		result.status, result.detail = "INVALID", "target does not match the relation fields"
	} else if ref.uid != "" && ref.uid != to.GetUID() {
		result.status, result.detail = "INVALID", "owner or object UID mismatch"
	} else if detail := missingTargetMember(to, ref.members); detail != "" {
		result.status, result.detail = "INVALID", detail
		if _, projected := s.origins[CacheKey(to)]; projected {
			result.status = "UNCHECKED"
		}
	} else if ref.Keyed {
		if present, known := s.hasKey(to, ref.Key, ref.volumeItem); !present {
			result.detail = fmt.Sprintf("key %q", ref.Key)
			switch {
			case ref.Optional:
				result.status = "OPTIONAL"
			case known:
				result.status = "MISSING KEY"
			default:
				result.status = "UNCHECKED"
			}
		}
	}
	if result.status == "OK" && ref.reciprocal != nil && s.Local != nil && s.origins[CacheKey(to)].Description == "" {
		detail, err := s.checkReciprocal(obj, to, ref.reciprocal)
		if err != nil {
			return result, err
		}
		if detail != "" {
			result.status, result.detail = "INVALID", detail
		}
	}
	return result, nil
}

// When a reference specifies both a port and a listener name, the same member
// of the target collection must satisfy both predicates.
func missingTargetMember(to *unstructured.Unstructured, members []requiredMember) string {
	for i, first := range members {
		collection := first.rule.collection
		sameCollection := func(other requiredMember) bool { return slices.Equal(other.rule.collection, collection) }
		if slices.ContainsFunc(members[:i], sameCollection) {
			continue
		}
		items, _ := FieldAt(to.Object, collection).([]any)
		matches := func(item any) bool {
			for _, member := range members[i:] {
				if sameCollection(member) {
					value, ok := selectionValue(FieldAt(item, member.rule.memberKey))
					if !ok || value != member.value {
						return false
					}
				}
			}
			return true
		}
		if !slices.ContainsFunc(items, matches) {
			var fields []string
			for _, member := range members[i:] {
				if sameCollection(member) {
					value := fmt.Sprint(member.value)
					if name, ok := member.value.(string); ok {
						value = fmt.Sprintf("%q", name)
					}
					fields = append(fields, member.field+"="+value)
				}
			}
			return fmt.Sprintf("no matching member in .%s for %s", strings.Join(collection, "."), strings.Join(fields, ", "))
		}
	}
	return ""
}

func (edge *Association) targetMembers(raw locatedValue) ([]requiredMember, error) {
	if edge.selects == nil && len(edge.requiredMembers) == 0 {
		return nil, nil
	}
	ref, base := raw.value, raw.path
	if edge.Via == "nameRef" {
		if raw.parent == nil {
			return nil, fmt.Errorf("cannot locate the enclosing reference to check target members")
		}
		ref = raw.parent
		if i := strings.LastIndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
	}
	var members []requiredMember
	add := func(rule *targetCollection) error {
		if rule == nil || !rule.appliesTo(edge.To) {
			return nil
		}
		key, err := rule.value(ref)
		if err == nil && key != nil {
			field := base + "." + strings.Join(rule.refKey, ".")
			members = append(members, requiredMember{rule, field, key})
		}
		return err
	}
	if err := add(edge.selects); err != nil {
		return nil, err
	}
	for _, rule := range edge.requiredMembers {
		if err := add(rule); err != nil {
			return nil, err
		}
	}
	return members, nil
}

func (s *Snapshot) lookup(k schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	k.Version = ""
	return s.byIdentity[ObjectCacheKey{ResourceScope{k, ns}, name}]
}

func (s *Snapshot) hasKey(to *unstructured.Unstructured, key string, volumeItem bool) (bool, bool) {
	id := CacheKey(to)
	projected := s.mergedKeys[id]
	if projected.keys[key] {
		return true, true
	}
	if origin, ok := s.origins[id]; ok {
		if origin.keys[key] {
			return true, true
		}
		return false, !origin.openKeys && !projected.openKeys
	}
	data, _ := to.Object["data"].(map[string]any)
	if _, ok := data[key]; ok {
		return true, true
	}
	if volumeItem && to.GroupVersionKind().GroupKind() == (schema.GroupKind{Kind: "ConfigMap"}) {
		binary, _ := to.Object["binaryData"].(map[string]any)
		if _, ok := binary[key]; ok {
			return true, true
		}
	}
	return false, !projected.openKeys
}

func (s *Snapshot) expectations(ctx context.Context, obj *unstructured.Unstructured, target *schema.GroupVersionKind) ([]expectedRef, error) {
	var out []expectedRef
	// Ownership is a separate check from a catalog-declared Secret dependency.
	if target == nil {
		for _, owner := range obj.GetOwnerReferences() {
			k, err := (KindSpec{owner.APIVersion, owner.Kind}).GVK()
			if err != nil {
				return nil, err
			}
			if owner.Name == "" {
				return nil, errors.New("ownerReference lacks a name")
			}
			out = append(out, expectedRef{boundReference: boundReference{RelationTarget: RelationTarget{Name: owner.Name, uid: owner.UID}}, kind: k, relation: "ownerReferences", field: ".metadata.ownerReferences"})
		}
	}
	for _, e := range s.Catalog.RelationsByKind.ForKind(obj.GroupVersionKind()) {
		if !e.MatchesSource(obj.Object) || target != nil && !s.Catalog.referenceTo(e, *target) {
			continue
		}
		if e.PropertyRef != nil {
			edge := *e
			edge.To = s.Catalog.PreferredVersion(e.To)
			found, value, err := s.byProperty(ctx, obj, Step{Edge: &edge})
			if err != nil {
				return nil, err
			}
			if value != "" {
				ref := expectedRef{kind: e.To, relation: e.ID, field: e.PropertyRef.source}
				for _, match := range found {
					ref.matched, ref.Name, ref.Namespace = match, match.GetName(), match.GetNamespace()
					out = append(out, ref)
				}
				if len(found) == 0 {
					ref.finding = "MISSING"
					ref.Name = "[" + e.PropertyRef.target + "=" + value + "]"
					ref.detail = "no target with matching property"
					out = append(out, ref)
				}
			}
			continue
		}
		if e.FieldMatch != nil {
			refs, err := s.namedFieldReferences(ctx, obj, e)
			if err != nil {
				return nil, err
			}
			out = append(out, refs...)
		}
		if !readsReferences(e) {
			continue
		}
		// Namespace is the scope of this input, often supplied by the CI job.
		if slices.Equal(e.fields, []string{".metadata.namespace"}) && e.To.Kind == "Namespace" {
			continue
		}
		if e.produces != nil {
			skip, err := producerBool(e.produces.skip, obj)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
		}
		if e.Bind != nil {
			members, err := e.Scope.AllMembers(obj.Object)
			if err != nil {
				return nil, err
			}
			for _, m := range members {
				ref, found, err := e.BindingAt(obj.Object, m.Data, true)
				if err != nil {
					return nil, err
				}
				if !found {
					continue
				}
				var path string
				for _, pos := range m.Trail {
					path += "." + strings.Join(pos.Path.Fields, ".") + fmt.Sprintf("[%d]", pos.Index)
				}
				namePath := append(slices.Clone(e.Bind.path), e.Bind.name...)
				for _, f := range namePath {
					path += "." + f
				}
				var members []requiredMember
				if len(e.requiredMembers) != 0 {
					parentPath := namePath
					if len(parentPath) > 0 {
						parentPath = parentPath[:len(parentPath)-1]
					}
					parent, _ := FieldAt(m.Data, parentPath).(map[string]any)
					members, err = e.targetMembers(locatedValue{parent: parent, path: path})
					if err != nil {
						return nil, fmt.Errorf("%s %s: %w", e.ID, path, err)
					}
				}
				out = append(out, expectedRef{boundReference: ref, kind: e.To, relation: e.ID, field: path, scoped: true, members: members, reciprocal: e.Reciprocal})
			}
			continue
		}
		if e.nameTemplate != nil {
			refs, err := e.References(obj)
			if err != nil {
				return nil, err
			}
			for _, ref := range refs {
				members, err := e.targetMembers(locatedValue{parent: obj.Object})
				if err != nil {
					return nil, fmt.Errorf("%s: %w", e.ID, err)
				}
				out = append(out, expectedRef{boundReference: boundReference{RelationTarget: ref}, kind: e.To, relation: e.ID, field: "(nameTemplate)", members: members, reciprocal: e.Reciprocal})
			}
			continue
		}
		for i, path := range e.fields {
			values, simple, err := referenceValues(obj.Object, path)
			if err != nil {
				return nil, err
			}
			if !simple {
				found, err := e.Paths[i].FindResults(obj.Object)
				if err != nil {
					return nil, fmt.Errorf("cannot read %s", path)
				}
				for _, group := range found {
					for _, v := range group {
						if v.IsValid() {
							values = append(values, locatedValue{value: v.Interface(), path: path})
						}
					}
				}
			}
			for _, v := range values {
				kind := e.To
				if e.AnyTarget && target != nil {
					kind = *target
				} else if e.AnyTarget {
					ref, err := parseObjectRef(v.value, e.DefaultGroupFor(v.value), e.DefaultKind)
					if err != nil {
						return nil, err
					}
					if ref.target.Name == "" {
						continue
					}
					if ref.kind.Kind == "" && ref.resource != "" {
						kind, err = s.EntityKind(SchemaName(ref.resource, ref.kind.Group))
						if err != nil {
							return nil, err
						}
					} else {
						kind = s.Catalog.Preferred[ref.kind]
						if kind.Empty() {
							if m, ok := v.value.(map[string]any); ok {
								if version, ok := m["apiVersion"].(string); ok {
									gv, err := schema.ParseGroupVersion(version)
									if err != nil {
										return nil, err
									}
									kind = gv.WithKind(ref.kind.Kind)
								}
							}
						}
						if kind.Empty() {
							kind, err = s.EntityKind(SchemaName(ref.kind.Kind, ref.kind.Group))
							if err != nil {
								return nil, fmt.Errorf("%s: cannot resolve target type %s", e.ID, ref.kind)
							}
						}
					}
					if slices.Contains(e.ExcludeGroups, kind.Group) || len(e.MatchKinds) > 0 && !slices.Contains(e.MatchKinds, TargetGroupKind{kind.Group, kind.Kind}) || e.Subresource != "" && !s.Catalog.HasSubresource(kind, e.Subresource) {
						continue
					}
				}
				edge := *e
				edge.To = kind
				target, err := edge.referencedTarget(v.value, s.Catalog.ResourceForKind(kind))
				if err != nil {
					return nil, err
				}
				if target.Name == "" {
					continue
				}
				ref := boundReference{RelationTarget: target}
				if kind.Group == "" && (kind.Kind == "Secret" || kind.Kind == "ConfigMap") {
					fields := v.parent
					if e.Via == "objectRef" {
						fields, _ = v.value.(map[string]any)
					}
					ref.Optional, _ = fields["optional"].(bool)
					ref.Key, ref.Keyed = fields["key"].(string)
					if items, ok := fields["items"].([]any); ok {
						base := v.path
						if e.Via == "nameRef" {
							if i := strings.LastIndexByte(base, '.'); i >= 0 {
								base = base[:i]
							}
						}
						for index, item := range items {
							if m, ok := item.(map[string]any); ok {
								if key, ok := m["key"].(string); ok {
									keyRef := ref
									keyRef.Key, keyRef.Keyed = key, true
									out = append(out, expectedRef{boundReference: keyRef, kind: kind, relation: e.ID, field: fmt.Sprintf("%s.items[%d].key", base, index), volumeItem: true})
								}
							}
						}
					}
				}
				members, err := edge.targetMembers(v)
				if err != nil {
					return nil, fmt.Errorf("%s %s: %w", e.ID, v.path, err)
				}
				out = append(out, expectedRef{boundReference: ref, kind: kind, relation: e.ID, field: v.path, members: members, reciprocal: e.Reciprocal})
			}
		}
	}
	// An aggregate template relation and a scoped env relation can describe
	// the very same field. Report its more specific binding once.
	type occurrence struct {
		path   string
		target schema.GroupVersionKind
		ref    boundReference
	}
	byField := map[occurrence]expectedRef{}
	for _, ref := range out {
		key := occurrence{ref.field, ref.kind, ref.boundReference}
		if old, ok := byField[key]; !ok || ref.scoped && !old.scoped {
			byField[key] = ref
		}
	}
	out = slices.Collect(maps.Values(byField))
	slices.SortFunc(out, func(a, b expectedRef) int {
		return strings.Compare(a.field+"|"+a.relation+"|"+a.kind.String()+"|"+a.Name+"|"+a.Key, b.field+"|"+b.relation+"|"+b.kind.String()+"|"+b.Name+"|"+b.Key)
	})
	return out, nil
}

// Only an authored target name is a required reference. Other field matches
// (for example, membership by loggingRef) may legitimately return no objects.
func (s *Snapshot) namedFieldReferences(ctx context.Context, obj *unstructured.Unstructured, edge *Association) ([]expectedRef, error) {
	var refs []expectedRef
	for _, pair := range edge.FieldMatch.pairs {
		if !slices.Equal(pair.target, []string{"metadata", "name"}) {
			continue
		}
		positions, err := pair.source.positions(obj.Object)
		if err != nil || len(positions) == 0 {
			return nil, err
		}
		found, err := s.relatedByFields(ctx, obj, Step{Edge: edge}, nil)
		if err != nil {
			return nil, err
		}
		namespace := obj.GetNamespace()
		parentMissing := false
		if domain := edge.FieldMatch.Domain; domain != nil {
			parentMissing = s.Catalog.Preferred[edge.FieldMatch.parent.GroupKind()].Empty()
			if s.Local != nil {
				parentMissing = !slices.ContainsFunc(s.Local.Kinds, func(k schema.GroupVersionKind) bool {
					return k.GroupKind() == edge.FieldMatch.parent.GroupKind()
				})
			}
			if !(parentMissing && domain.OfflineFallback == "sameNamespace") {
				namespace = "*"
			}
		} else if edge.Namespaces != nil {
			targets, err := s.targetNamespaces(ctx, obj, edge)
			if err != nil {
				return nil, err
			}
			namespace = "*"
			if len(targets) == 1 && targets[0] != "" {
				namespace = targets[0]
			}
		}
		for _, pos := range positions {
			name, ok := pos.raw.(string)
			if !ok || name == "" {
				return nil, fmt.Errorf("%s.%s needs a target name at %s", obj.GetKind(), edge.ID, pos.Location())
			}
			ref := expectedRef{kind: edge.To, relation: edge.ID, field: "." + pos.Location()}
			ref.Name = name
			matched := false
			for _, obj := range found {
				if obj.GetName() == name {
					ref.Namespace = obj.GetNamespace()
					refs = append(refs, ref)
					matched = true
				}
			}
			if matched {
				continue
			}
			if namespace == "*" && parentMissing {
				ref.finding, ref.detail = "UNCHECKED", "missing relation scope "+edge.FieldMatch.parent.Kind
			}
			if s.Catalog.ScopeForKind(edge.To).Name() != meta.RESTScopeNameRoot {
				ref.Namespace = namespace
			}
			ref.unmatched = true
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

type locatedValue struct {
	value  any
	parent map[string]any
	path   string
}

// Preserve the parent and array indices for optional references, keys and diagnostics.
// Complex Kubernetes JSONPaths still use the catalog's compiled evaluator.
func referenceValues(root map[string]any, path string) ([]locatedValue, bool, error) {
	var parts []string
	for _, part := range strings.Split(strings.TrimPrefix(path, "."), ".") {
		if !IsIdentifier(strings.TrimSuffix(part, "[*]")) {
			return nil, false, nil
		}
		parts = append(parts, part)
	}
	values := []locatedValue{{value: root}}
	for _, part := range parts {
		var next []locatedValue
		field, array := strings.CutSuffix(part, "[*]")
		for _, v := range values {
			m, ok := v.value.(map[string]any)
			if !ok {
				return nil, true, fmt.Errorf("expected object at %s", v.path)
			}
			raw := m[field]
			if raw == nil {
				continue
			}
			p := v.path + "." + field
			if array {
				list, ok := raw.([]any)
				if !ok {
					return nil, true, fmt.Errorf("expected a list at %s", p)
				}
				for i, item := range list {
					next = append(next, locatedValue{item, m, fmt.Sprintf("%s[%d]", p, i)})
				}
			} else {
				next = append(next, locatedValue{raw, m, p})
			}
		}
		values = next
	}
	return values, true, nil
}
