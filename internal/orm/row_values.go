package orm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type rowCell struct {
	key, source, Value string
	sourceRef          map[string]any
}

// Preserve the Kubernetes error for status checks while keeping its text in
// the same diagnostic line as the relation and object.
type relationReadError struct{ error }

func (e relationReadError) Error() string { return SingleLine(e.error.Error()) }

func (e relationReadError) Unwrap() error { return e.error }

func (s rowSource) project(ctx context.Context, root *unstructured.Unstructured, member any, reader ObjectGetter, add func(string, rowCell)) error {
	for _, v := range s.values {
		if v.spec.When != "" && FieldAt(member, v.when) == nil {
			continue
		}
		var cells []rowCell
		var matched bool
		var err error
		if len(v.edges) > 0 {
			cells, matched, err = v.RelatedCells(ctx, root, member, reader, s.entries)
		} else {
			cells, matched, err = v.localCell(root.Object, member)
		}
		if err != nil {
			return err
		}
		if !matched {
			continue
		}
		// An optional, missing target/key also matches. It contributes no rows
		// and must not activate a literal or fallback alternative.
		if len(cells) == 0 {
			return nil
		}
		if s.entries {
			var prefix string
			if s.prefix != nil {
				if value := FieldAt(member, s.prefix); value != nil {
					var ok bool
					prefix, ok = value.(string)
					if !ok {
						return fmt.Errorf("entries prefix must be a string")
					}
				}
			}
			for _, cell := range cells {
				add(prefix+cell.key, cell)
			}
		} else {
			name, ok := FieldAt(member, s.name).(string)
			if !ok {
				return fmt.Errorf("row name must be a string")
			}
			add(name, cells[0])
		}
		return nil
	}
	return nil
}

func (v rowValue) localCell(root map[string]any, member any) ([]rowCell, bool, error) {
	var raw any
	var detail string
	switch {
	case v.spec.Literal != nil:
		raw = *v.spec.Literal
	case v.spec.RootPathFrom != "":
		path := FieldAt(member, v.field)
		if path == nil {
			return nil, false, nil
		}
		var ok bool
		detail, ok = path.(string)
		if !ok {
			return nil, false, fmt.Errorf("rootPathFrom needs a string field")
		}
		raw = indirectRootField(root, detail)
	default:
		raw = FieldAt(member, v.field)
	}
	if raw == nil {
		if v.spec.Default == nil {
			return nil, false, nil
		}
		raw = *v.spec.Default
	}
	value, err := projectedText(raw, "")
	if err != nil {
		return nil, false, err
	}
	if v.spec.SourceDetail != "" {
		if d := FieldAt(member, v.detail); d != nil {
			var ok bool
			detail, ok = d.(string)
			if !ok {
				return nil, false, fmt.Errorf("sourceDetail needs a string field")
			}
		}
	}
	source := v.spec.Source
	if detail != "" {
		if source != "" {
			source += "/"
		}
		source += detail
	}
	return []rowCell{{source: source, Value: value}}, true, nil
}

// Object-supplied paths are field names, optionally followed by one literal
// map subscript. A key containing dots or slashes stays a single map key.
func indirectRootField(root map[string]any, path string) any {
	base, key, indexed := strings.Cut(strings.TrimPrefix(path, "."), "['")
	if base == "" {
		return nil
	}
	fields := strings.Split(base, ".")
	if indexed {
		key, ok := strings.CutSuffix(key, "']")
		if !ok {
			return nil
		}
		fields = append(fields, key)
	}
	value := FieldAt(root, fields)
	switch value.(type) {
	case map[string]any, []any:
		return nil
	}
	return value
}

func (v rowValue) RelatedCells(ctx context.Context, root *unstructured.Unstructured, member any, reader ObjectGetter, entries bool) ([]rowCell, bool, error) {
	// Polymorphic references have one edge per allowed target kind.
	for _, e := range v.edges {
		ref, matched, err := e.BindingAt(root.Object, member, true)
		if err != nil {
			return nil, false, err
		}
		if !matched {
			continue
		}
		identity := SingleLine(e.To.Kind + "/" + ref.Name)
		if reader == nil {
			return nil, true, fmt.Errorf("relation %q needs an API client to read %s", e.ID, identity)
		}
		if q, ok := reader.(interface{ MissingSourcesAllowed() bool }); ok && q.MissingSourcesAllowed() {
			ref.Optional = true
		}
		namespace, matched, err := ref.projectionNamespace(reader, e.To, root.GetNamespace())
		if err != nil {
			return nil, true, fmt.Errorf("relation %q: %w", e.ID, err)
		}
		if !matched {
			continue
		}
		target, err := reader.Get(ctx, e.To, namespace, ref.Name, v.fullTarget)
		if err != nil {
			if ref.Optional && apierrors.IsNotFound(err) {
				return nil, true, nil
			}
			return nil, true, fmt.Errorf("relation %q reading %s: %w", e.ID, identity, relationReadError{err})
		}
		if ref.uid != "" && ref.uid != target.GetUID() {
			if ref.Optional {
				return nil, true, nil
			}
			return nil, true, fmt.Errorf("relation %q: %s has been replaced", e.ID, identity)
		}
		cells, err := v.targetCells(FieldAt(target.Object, v.field), ref, identity, entries)
		if err != nil {
			return nil, true, fmt.Errorf("relation %q on %s: %w", e.ID, identity, err)
		}
		for i := range cells {
			source := map[string]any{
				"apiVersion": e.To.GroupVersion().String(), "kind": e.To.Kind,
				"name": ref.Name, "namespace": namespace,
			}
			if uid := target.GetUID(); uid != "" {
				source["uid"] = string(uid)
			}
			if entries || ref.Keyed {
				source["key"] = cells[i].key
			}
			cells[i].sourceRef = source
		}
		return cells, true, nil
	}
	return nil, false, nil
}

func (ref RelationTarget) projectionNamespace(reader ObjectGetter, kind schema.GroupVersionKind, sourceNamespace string) (string, bool, error) {
	if ref.resource == "" && ref.Namespace == "" {
		return sourceNamespace, true, nil
	}
	mapper, ok := reader.(interface {
		Mapping(schema.GroupVersionKind) (*meta.RESTMapping, error)
	})
	if !ok {
		if ref.resource != "" {
			return "", false, fmt.Errorf("API discovery is required to identify the referenced resource")
		}
		return ref.Namespace, true, nil
	}
	mapping, err := mapper.Mapping(kind)
	if err != nil || ref.resource != "" && mapping.Resource.Resource != ref.resource {
		return "", false, err
	}
	ns, matched := ref.targetNamespace(mapping, sourceNamespace)
	return ns, matched, nil
}

func (v rowValue) targetCells(raw any, ref boundReference, identity string, entries bool) ([]rowCell, error) {
	if !entries && !ref.Keyed {
		if raw == nil {
			if ref.Optional {
				return nil, nil
			}
			return nil, fmt.Errorf("missing target field %q", v.spec.TargetPath)
		}
		value, err := projectedText(raw, v.spec.Decode)
		if err != nil {
			return nil, err
		}
		return []rowCell{{source: identity, Value: value}}, nil
	}
	data, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return nil, fmt.Errorf("target field %q must be a map", v.spec.TargetPath)
	}
	var keys []string
	if entries {
		keys = slices.Sorted(maps.Keys(data))
	} else {
		if _, ok := data[ref.Key]; !ok {
			if ref.Optional {
				return nil, nil
			}
			return nil, fmt.Errorf("key %q is missing", ref.Key)
		}
		keys = []string{ref.Key}
	}
	cells := make([]rowCell, 0, len(keys))
	for _, key := range keys {
		value, err := projectedText(data[key], v.spec.Decode)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", key, err)
		}
		cells = append(cells, rowCell{key: key, source: identity + "#" + key, Value: value})
	}
	return cells, nil
}

func projectedText(raw any, decode string) (string, error) {
	if decode == "base64" {
		text, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("base64 needs a string")
		}
		b, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return "", fmt.Errorf("invalid base64")
		}
		if !utf8.Valid(b) {
			return strconv.Quote(string(b)), nil
		}
		return string(b), nil
	}
	switch raw.(type) {
	case string, bool, int, int32, int64, float32, float64, json.Number:
		return fmt.Sprint(raw), nil
	default:
		return "", fmt.Errorf("expected a scalar value, got %T", raw)
	}
}
