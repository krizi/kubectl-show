package orm

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type scopeSpec struct {
	Under string   `yaml:"under"`
	Path  string   `yaml:"path"`
	Paths []string `yaml:"paths"`
}

type RowScope struct {
	Name         string
	spec         scopeSpec
	under        *RowScope
	Paths        [][]CollectionPath
	metadataOnly bool
}

type ScopePosition struct {
	Path  CollectionPath
	Index int
	Item  any
}

type scopeMember struct {
	Data  any
	Trail []ScopePosition
}

// Rebuild dependent scopes when a user layer overrides an ancestor. Views
// and inherited relations must share the new set of physical collection paths.
func CompileScopes(inherited map[string]*RowScope, added map[string]scopeSpec) (map[string]*RowScope, error) {
	if len(added) == 0 {
		return inherited, nil
	}
	specs := make(map[string]scopeSpec, len(inherited)+len(added))
	for name, scope := range inherited {
		specs[name] = scope.spec
	}
	maps.Copy(specs, added)
	resolved := make(map[string]*RowScope, len(specs))
	visiting := make(map[string]bool)
	var resolve func(string) (*RowScope, error)
	resolve = func(name string) (*RowScope, error) {
		if scope := resolved[name]; scope != nil {
			return scope, nil
		}
		spec, ok := specs[name]
		if !ok {
			return nil, fmt.Errorf("unknown scope %q", name)
		}
		if visiting[name] {
			return nil, fmt.Errorf("cycle in scope %q", name)
		}
		visiting[name] = true
		scope := &RowScope{Name: name, spec: spec, metadataOnly: true}
		if spec.Under != "" {
			parent, err := resolve(spec.Under)
			if err != nil {
				return nil, fmt.Errorf("scope %q: %w", name, err)
			}
			scope.under = parent
			scope.metadataOnly = parent.metadataOnly
		}
		paths := spec.Paths
		if spec.Path != "" && paths == nil {
			paths = []string{spec.Path}
		} else if spec.Path != "" || len(paths) == 0 {
			return nil, fmt.Errorf("scope %q needs either path or paths", name)
		}
		seen := make(map[string]bool)
		for _, path := range paths {
			column, tail, err := CompileField(name, path)
			if err != nil || len(column.Arrays) == 0 || tail != "@" {
				return nil, fmt.Errorf("scope %q: path %q must select collection members with [*]", name, path)
			}
			var segments []string
			for _, collection := range column.Arrays {
				segments = append(segments, collection.Key)
			}
			key := strings.Join(segments, "\x01")
			if seen[key] {
				return nil, fmt.Errorf("scope %q: duplicate collection path %q", name, path)
			}
			seen[key] = true
			scope.Paths = append(scope.Paths, column.Arrays)
			if scope.under == nil {
				scope.metadataOnly = scope.metadataOnly && MetadataField(path)
			}
		}
		resolved[name] = scope
		delete(visiting, name)
		return scope, nil
	}
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		if name == "" || strings.TrimSpace(name) != name {
			return nil, fmt.Errorf("invalid scope name %q", name)
		}
		if _, err := resolve(name); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// members starts at one parent. Keep positions rather than names: a name is
// not necessarily unique, and separate collections may use the same indices.
func (s *RowScope) members(data any) ([]scopeMember, error) {
	if s == nil {
		return []scopeMember{{Data: data}}, nil
	}
	var results []scopeMember
	for _, path := range s.Paths {
		items := []scopeMember{{Data: data}}
		for _, col := range path {
			var next []scopeMember
			for _, parent := range items {
				value := FieldAt(parent.Data, col.Fields)
				if value == nil {
					continue
				}
				list, ok := value.([]any)
				if !ok {
					return nil, fmt.Errorf("scope %q: %s must be an array", s.Name, strings.Join(col.Fields, "."))
				}
				for i, item := range list {
					trail := append(slices.Clip(parent.Trail), ScopePosition{col, i, item})
					next = append(next, scopeMember{item, trail})
				}
			}
			items = next
		}
		results = append(results, items...)
	}
	return results, nil
}

func (s *RowScope) AllMembers(root any) ([]scopeMember, error) {
	if s == nil || s.under == nil {
		return s.members(root)
	}
	parents, err := s.under.AllMembers(root)
	if err != nil {
		return nil, err
	}
	var results []scopeMember
	for _, parent := range parents {
		children, err := s.members(parent.Data)
		if err != nil {
			return nil, err
		}
		for i := range children {
			children[i].Trail = slices.Concat(parent.Trail, children[i].Trail)
		}
		results = append(results, children...)
	}
	return results, nil
}

type BindingSpec struct {
	Path              string `yaml:"path"`
	Name              string `yaml:"name"`
	Namespace         string `yaml:"namespace"`
	NamespaceFallback string `yaml:"namespaceFallback"`
	UID               string `yaml:"uid"`
	Key               string `yaml:"key"`
	Optional          string `yaml:"optional"`
}

type referenceBinding struct {
	path, name, key, optional, namespace, uid []string
	namespaceFallback                         []string
}

// A binding names exactly one reference per member. Arrays belong in a
// scope, where their indices are available to both the table and the query.
func staticFieldPath(raw string) ([]string, error) {
	if raw == "@" || raw == "$" {
		return []string{}, nil
	}
	nodes, err := pathNodes(NormalizePath(raw))
	if err != nil {
		return nil, err
	}
	if fields, ok := fieldNames(nodes); ok {
		return fields, nil
	}
	return nil, fmt.Errorf("expected a single field path, got %q", raw)
}

func (s BindingSpec) Compile() (*referenceBinding, error) {
	b := &referenceBinding{}
	for _, field := range []struct {
		name, path string
		result     *[]string
		required   bool
	}{{"path", s.Path, &b.path, true}, {"name", s.Name, &b.name, true},
		{"namespace", s.Namespace, &b.namespace, false}, {"namespaceFallback", s.NamespaceFallback, &b.namespaceFallback, false},
		{"uid", s.UID, &b.uid, false},
		{"key", s.Key, &b.key, false}, {"optional", s.Optional, &b.optional, false}} {
		if field.path == "" {
			if field.required {
				return nil, fmt.Errorf("bind.%s is required", field.name)
			}
			continue
		}
		fields, err := staticFieldPath(field.path)
		if err != nil {
			return nil, fmt.Errorf("bind.%s: %w", field.name, err)
		}
		*field.result = fields
	}
	return b, nil
}

func metadataFields(fields []string) bool {
	return len(fields) > 0 && (fields[0] == "metadata" || fields[0] == "kind" || fields[0] == "apiVersion")
}

func (b *referenceBinding) metadataOnly(values bool) bool {
	if !b.fallbackMetadataOnly() {
		return false
	}
	if len(b.path) > 0 {
		return metadataFields(b.path)
	}
	return metadataFields(b.name) && (b.namespace == nil || metadataFields(b.namespace)) && (b.uid == nil || metadataFields(b.uid)) &&
		(!values || (b.key == nil || metadataFields(b.key)) && (b.optional == nil || metadataFields(b.optional)))
}

func (b *referenceBinding) fallbackMetadataOnly() bool {
	return b == nil || b.namespaceFallback == nil || metadataFields(b.namespaceFallback)
}

// A root binding can get its name from metadata and its key from spec. The
// graph needs the former, a view that reads a referenced value needs both.
func (e *Association) BindingMetadataOnly() bool {
	if e.Bind != nil && e.Scope == nil {
		return e.Bind.metadataOnly(true)
	}
	return e.MetadataOnly
}

type boundReference struct {
	RelationTarget
	Key             string
	Keyed, Optional bool
}

func (e *Association) BindingAt(root, data any, values bool) (boundReference, bool, error) {
	if e.Bind == nil {
		refs, err := e.pathReferences(data, schema.GroupResource{})
		if err != nil || len(refs) == 0 {
			return boundReference{}, false, err
		}
		if len(refs) > 1 {
			return boundReference{}, false, fmt.Errorf("relation %q has several targets on this row, declare a scope for each reference", e.ID)
		}
		ref := refs[0]
		return boundReference{RelationTarget: ref}, true, nil
	}
	b := e.Bind
	ref := FieldAt(data, b.path)
	if ref == nil {
		return boundReference{}, false, nil
	}
	name, ok := FieldAt(ref, b.name).(string)
	if ok && name == "" && len(b.name) == 0 {
		return boundReference{}, false, nil
	}
	if !ok || name == "" {
		return boundReference{}, false, fmt.Errorf("relation %q: bound name must be a nonempty string", e.ID)
	}
	if !e.acceptsName(name) {
		return boundReference{}, false, nil
	}
	result := boundReference{RelationTarget: RelationTarget{Name: name}}
	if b.namespace != nil {
		if value := FieldAt(ref, b.namespace); value != nil {
			result.Namespace, ok = value.(string)
			if !ok {
				return boundReference{}, false, fmt.Errorf("relation %q: bound namespace must be a string", e.ID)
			}
		}
	}
	if result.Namespace == "" && b.namespaceFallback != nil {
		value := FieldAt(root, b.namespaceFallback)
		if value == nil {
			return boundReference{}, false, nil
		}
		result.Namespace, ok = value.(string)
		if !ok {
			return boundReference{}, false, fmt.Errorf("relation %q: bound namespaceFallback must be a string", e.ID)
		}
		if result.Namespace == "" {
			return boundReference{}, false, nil
		}
	}
	if b.uid != nil {
		if value := FieldAt(ref, b.uid); value != nil {
			uid, ok := value.(string)
			if !ok {
				return boundReference{}, false, fmt.Errorf("relation %q: bound uid must be a string", e.ID)
			}
			result.uid = types.UID(uid)
		}
	}
	if values {
		if b.key != nil {
			result.Keyed = true
			result.Key, ok = FieldAt(ref, b.key).(string)
			if !ok {
				return boundReference{}, false, fmt.Errorf("relation %q: bound key must be a string", e.ID)
			}
		}
		if b.optional != nil {
			if optional := FieldAt(ref, b.optional); optional != nil {
				result.Optional, ok = optional.(bool)
				if !ok {
					return boundReference{}, false, fmt.Errorf("relation %q: bound optional must be a boolean", e.ID)
				}
			}
		}
	}
	return result, true, nil
}
