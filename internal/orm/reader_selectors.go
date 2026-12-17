package orm

import (
	"context"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// A selector can discover targets in namespaces selected by their labels,
// or in an explicit list of namespace names with an optional all-namespaces flag.
type selectorNamespaceSpec struct {
	Selector string `yaml:"selector"`
	Names    string `yaml:"names"`
	All      string `yaml:"all"`
	OnEmpty  string `yaml:"onEmpty"`
}

type SelectorNamespaces struct {
	Selector, names, all []string
	onEmpty              string
}

func (s selectorNamespaceSpec) compile() (*SelectorNamespaces, error) {
	if s.Selector == "" && s.Names == "" {
		return nil, fmt.Errorf("namespaces requires names or selector")
	}
	switch s.OnEmpty {
	case "", "local", "all", "none":
	default:
		return nil, fmt.Errorf("invalid namespaces.onEmpty %q", s.OnEmpty)
	}
	ns := &SelectorNamespaces{onEmpty: s.OnEmpty}
	for _, f := range []struct {
		path string
		dest *[]string
	}{{s.Selector, &ns.Selector}, {s.Names, &ns.names}, {s.All, &ns.all}} {
		if f.path != "" {
			p, err := staticFieldPath(f.path)
			if err != nil || len(p) == 0 {
				return nil, fmt.Errorf("namespaces: expected a field path, got %q", f.path)
			}
			*f.dest = p
		}
	}
	return ns, nil
}

func (q *Reader) targetNamespaces(ctx context.Context, source *unstructured.Unstructured, edge *Association) ([]string, error) {
	local := source.GetNamespace()
	if local == "" {
		local = q.Namespace
	}
	ns := edge.Namespaces
	if ns == nil {
		return []string{local}, nil
	}
	invalid := fmt.Errorf("relation %q on %s %q: invalid namespace selection", edge.ID, source.GetKind(), source.GetName())
	if ns.all != nil {
		all, _, err := unstructured.NestedBool(source.Object, ns.all...)
		if err != nil {
			return nil, invalid
		}
		if all {
			return []string{metav1.NamespaceAll}, nil
		}
	}
	var names []string
	if ns.names != nil {
		switch v := FieldAt(source.Object, ns.names).(type) {
		case nil:
		case string:
			if v != "" {
				names = []string{v}
			}
		case []any:
			var err error
			names, _, err = unstructured.NestedStringSlice(source.Object, ns.names...)
			if err != nil {
				return nil, invalid
			}
		default:
			return nil, invalid
		}
	}
	for _, name := range names {
		if len(validation.IsDNS1123Label(name)) != 0 {
			return nil, invalid
		}
	}
	if ns.Selector != nil {
		if raw := FieldAt(source.Object, ns.Selector); raw != nil {
			selector, err := selectorFromValue(raw)
			if err != nil {
				return nil, invalid
			}
			if selector.Empty() {
				return []string{metav1.NamespaceAll}, nil
			}
			selected, err := q.namespacesMatching(ctx, selector)
			if err != nil {
				return nil, err
			}
			names = append(names, selected...)
			slices.Sort(names)
			return slices.Compact(names), nil
		}
	}
	if len(names) > 0 || ns.onEmpty == "none" {
		return names, nil
	}
	if ns.onEmpty == "all" {
		return []string{metav1.NamespaceAll}, nil
	}
	return []string{local}, nil
}

func (q *Reader) namespacesMatching(ctx context.Context, selector labels.Selector) ([]string, error) {
	key := selector.String()
	if names, ok := q.namespaceSelections[key]; ok {
		return names, nil
	}
	objects, err := q.Selected(ctx, schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, "", false,
		metav1.ListOptions{LabelSelector: key, Limit: q.ChunkSize})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(objects))
	for _, obj := range objects {
		names = append(names, obj.GetName())
	}
	q.namespaceSelections[key] = names
	return names, nil
}

func (q *Reader) relatedBySelector(ctx context.Context, obj *unstructured.Unstructured, step Step, full bool) ([]*unstructured.Unstructured, error) {
	edge := step.Edge
	var matches ObjectMatches
	if !step.Reverse {
		selectors, err := edge.Selectors(obj)
		if err != nil {
			return nil, err
		}
		for _, sel := range selectors {
			objects, err := q.SelectorTargets(ctx, obj, edge, sel, full)
			if err != nil {
				return nil, err
			}
			matches.Add(objects...)
			if q.SelectorLocations != nil && len(objects) > 0 {
				location := sel.Location()
				for _, target := range objects {
					q.noteSelector(edge, obj, target, location)
				}
			}
		}
		return matches.Items, nil
	}

	ns := obj.GetNamespace()
	if ns == "" || edge.Namespaces != nil {
		ns = q.Namespace
	} else if edge.selectorLabels != nil && edge.selectorLabels.crossNamespace() {
		// The selected target's namespace cannot identify the namespace of its referrer.
		ns = metav1.NamespaceAll
	}
	candidates, err := q.Selected(ctx, step.Target(), ns, !edge.MetadataOnly, metav1.ListOptions{Limit: q.ChunkSize})
	if err != nil {
		return nil, err
	}
	for _, source := range candidates {
		selectors, err := edge.Selectors(source)
		if err != nil {
			return nil, err
		}
		for _, sel := range selectors {
			if sel.Unavailable != "" || !sel.objects.Matches(labels.Set(obj.GetLabels())) {
				continue
			}
			if targetNS := obj.GetNamespace(); targetNS != "" {
				names, err := q.selectorNamespaces(ctx, source, edge, sel)
				if err != nil {
					return nil, err
				}
				if !sel.matchesNamespace(targetNS) || !slices.Contains(names, "") && !slices.Contains(names, targetNS) {
					continue
				}
			}
			if hasTerms(sel.fields) {
				target, err := q.WithFields(ctx, obj)
				if err != nil {
					return nil, err
				}
				if target == nil || !edge.selectorLabels.matchesFields(sel.fields, target.Object) {
					continue
				}
			}
			matches.Add(source)
			if q.SelectorLocations == nil {
				break
			}
			q.noteSelector(edge, source, obj, sel.Location())
		}
	}
	return q.matchingObjects(ctx, step.Target(), matches.Items, full)
}

func (c *selectorLabelConfig) crossNamespace() bool {
	return c.Scope == "selector" || c.Scope == "cluster" || c.NamespaceField != ""
}

func (q *Reader) selectorNamespaces(ctx context.Context, source *unstructured.Unstructured, edge *Association, sel selectorMatch) ([]string, error) {
	cfg := edge.selectorLabels
	if cfg == nil {
		return q.targetNamespaces(ctx, source, edge)
	}
	ns := source.GetNamespace() // a cluster-scoped source can select across namespaces
	if cfg.Scope == "cluster" || cfg.Scope == "selector" && (hasTerms(sel.names) || hasTerms(sel.namespaceLabels)) {
		ns = ""
	}
	if sel.namespace != "" {
		ns = sel.namespace
	}
	if hasTerms(sel.namespaceLabels) {
		names, err := q.namespacesMatching(ctx, sel.namespaceLabels)
		if err != nil {
			return nil, err
		}
		var matching []string
		for _, name := range names {
			if (ns == "" || name == ns) && sel.matchesNamespace(name) {
				matching = append(matching, name)
			}
		}
		return matching, nil
	}
	if ns != "" {
		if !sel.matchesNamespace(ns) {
			return nil, nil
		}
		return []string{ns}, nil
	}
	return sel.namespaceCandidates(), nil
}

// One selector at a time so alternatives retain their own namespace and row.
func (q *Reader) SelectorTargets(ctx context.Context, source *unstructured.Unstructured, edge *Association, sel selectorMatch, full bool) ([]*unstructured.Unstructured, error) {
	if sel.Unavailable != "" {
		return nil, nil
	}
	namespaces, err := q.selectorNamespaces(ctx, source, edge, sel)
	if err != nil {
		return nil, err
	}
	var result []*unstructured.Unstructured
	for _, ns := range namespaces {
		selected, err := q.Selected(ctx, edge.To, ns, full || hasTerms(sel.fields), metav1.ListOptions{LabelSelector: sel.objects.String(), Limit: q.ChunkSize})
		if err != nil {
			return nil, err
		}
		for _, target := range selected {
			if sel.matchesNamespace(target.GetNamespace()) && (!hasTerms(sel.fields) || edge.selectorLabels.matchesFields(sel.fields, target.Object)) {
				result = append(result, target)
			}
		}
	}
	return result, nil
}

func (e *Association) Selectors(obj *unstructured.Unstructured) ([]selectorMatch, error) {
	if len(e.matchAllWhenEmpty) > 0 {
		allEmpty := !slices.ContainsFunc(e.matchAllWhenEmpty, func(path []string) bool {
			switch v := FieldAt(obj.Object, path).(type) {
			case nil:
				return false
			case []any:
				return len(v) > 0
			default:
				return true
			}
		})
		if allEmpty {
			return []selectorMatch{{objects: labels.Everything()}}, nil
		}
	}
	var result []selectorMatch
	for _, path := range e.SelectorPaths {
		positions, err := path.positions(obj.Object)
		if err != nil {
			return nil, fmt.Errorf("relation %q on %s %q: cannot evaluate selector path", e.ID, obj.GetKind(), obj.GetName())
		}
		for _, pos := range positions {
			spec, err := e.selectorLabels.sourceSelector(pos.raw)
			if err != nil {
				return nil, fmt.Errorf("relation %q on %s %q: invalid selector source at %s", e.ID, obj.GetKind(), obj.GetName(), pos.Location())
			}
			if spec == nil {
				continue
			}
			sel, err := e.selectorLabels.prepare(pos, spec)
			if err != nil {
				return nil, fmt.Errorf("relation %q on %s %q: invalid label selector", e.ID, obj.GetKind(), obj.GetName())
			}
			if e.EmptyMatchesAll || !sel.empty() {
				result = append(result, sel)
			}
		}
	}
	return result, nil
}

func selectorFromValue(value any) (labels.Selector, error) {
	spec, err := readLabelSelector(value)
	if err != nil {
		return nil, err
	}
	return metav1.LabelSelectorAsSelector(spec)
}
