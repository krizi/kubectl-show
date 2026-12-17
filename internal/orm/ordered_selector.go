package orm

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Each target, or each named member of a target, takes the decision of its
// first matching rule. The catalog maps the rule's keys onto Kubernetes data.
type orderedSelector struct {
	Scope           string                  `yaml:"scope"`
	Labels          string                  `yaml:"labels"`
	FallbackLabels  string                  `yaml:"fallbackLabels"`
	NamespaceLabels string                  `yaml:"namespaceLabels"`
	Ignore          []string                `yaml:"ignore"`
	Fields          map[string]orderedField `yaml:"fields"`
	Members         *orderedMembers         `yaml:"members"`
	EnabledWhen     string                  `yaml:"enabledWhen"`
	path, fallback  []string
	enabled         *template.Template
}

type orderedField struct {
	Path  string `yaml:"path"`
	Regex bool   `yaml:"regex"`
	path  []string
}

type orderedMembers struct {
	Key   string `yaml:"key"`
	Scope string `yaml:"scope"`
	Path  string `yaml:"path"`
	path  []string
}

func (s *orderedSelector) compile(path string) error {
	if s.Scope != "" && s.Scope != "source" && s.Scope != "cluster" {
		return fmt.Errorf("rules.scope must be source or cluster")
	}
	parse := func(value string) ([]string, error) {
		p, err := staticFieldPath(value)
		if err != nil || len(p) == 0 {
			return nil, fmt.Errorf("orderedSelector requires a field path, got %q", value)
		}
		return p, nil
	}
	var err error
	if s.path, err = parse(path); err != nil {
		return err
	}
	if s.FallbackLabels != "" {
		if s.fallback, err = parse(s.FallbackLabels); err != nil {
			return err
		}
	}
	for key, f := range s.Fields {
		if f.path, err = parse(f.Path); err != nil {
			return err
		}
		s.Fields[key] = f
	}
	if m := s.Members; m != nil {
		if m.Key == "" || m.Scope == "" {
			return fmt.Errorf("rules.members requires a key and target scope")
		}
		if m.path, err = parse(m.Path); err != nil {
			return err
		}
	}
	if s.EnabledWhen != "" {
		s.enabled, err = template.New("rules.enabledWhen").Option("missingkey=default").Parse(s.EnabledWhen)
	}
	return err
}

type fieldChoice struct {
	path     []string
	values   []string
	patterns []*regexp.Regexp
}

func (f fieldChoice) matches(obj map[string]any) bool {
	value, ok := FieldAt(obj, f.path).(string)
	if !ok {
		return false
	}
	if len(f.patterns) == 0 {
		return slices.Contains(f.values, value)
	}
	return slices.ContainsFunc(f.patterns, func(re *regexp.Regexp) bool { return re.MatchString(value) })
}

type orderedRule struct {
	location                string
	include                 bool
	labels, namespaceLabels labels.Selector
	fields                  []fieldChoice
	members                 []string
}

func exactLabels(raw map[string]any, key string) (labels.Selector, error) {
	if key == "" || raw[key] == nil {
		return labels.Everything(), nil
	}
	values, _, err := unstructured.NestedStringMap(raw, key)
	if err != nil {
		return nil, fmt.Errorf("%s must contain string label values", key)
	}
	return labels.ValidatedSelectorFromSet(values)
}

func (s *orderedSelector) rule(raw map[string]any, location string, include bool) (orderedRule, error) {
	r := orderedRule{location: location, include: include}
	for key := range raw {
		_, mapped := s.Fields[key]
		if !mapped && key != s.Labels && key != s.NamespaceLabels && (s.Members == nil || key != s.Members.Key) && !slices.Contains(s.Ignore, key) {
			return r, fmt.Errorf("unsupported selector field %q", key)
		}
	}
	var err error
	if r.labels, err = exactLabels(raw, s.Labels); err != nil {
		return r, err
	}
	if r.namespaceLabels, err = exactLabels(raw, s.NamespaceLabels); err != nil {
		return r, err
	}
	if m := s.Members; m != nil && raw[m.Key] != nil {
		r.members, _, err = unstructured.NestedStringSlice(raw, m.Key)
		if err != nil {
			return r, fmt.Errorf("%s must be a list of names", m.Key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(s.Fields)) {
		if raw[key] == nil {
			continue
		}
		values, _, err := unstructured.NestedStringSlice(raw, key)
		if err != nil {
			return r, fmt.Errorf("%s must be a list of strings", key)
		}
		if len(values) == 0 {
			continue
		}
		f := s.Fields[key]
		choice := fieldChoice{path: f.path, values: values}
		if f.Regex {
			for _, pattern := range values {
				re, err := regexp.Compile(pattern)
				if err != nil {
					return r, fmt.Errorf("%s contains an unsupported regular expression %q: %w", key, pattern, err)
				}
				choice.patterns = append(choice.patterns, re)
			}
		}
		r.fields = append(r.fields, choice)
	}
	return r, nil
}

type orderedRules struct {
	rules               []orderedRule
	hasSelect, byMember bool
	needsFields         bool
}

func (s *orderedSelector) read(source *unstructured.Unstructured) (orderedRules, error) {
	var result orderedRules
	if s.enabled != nil {
		var text strings.Builder
		if err := s.enabled.Execute(&text, map[string]any{"Resource": source.Object}); err != nil {
			return result, fmt.Errorf("cannot evaluate rules.enabledWhen")
		}
		enabled, err := strconv.ParseBool(strings.TrimSpace(text.String()))
		if err != nil {
			return result, fmt.Errorf("rules.enabledWhen must return a boolean")
		}
		if !enabled {
			return result, nil
		}
	}
	path := strings.Join(s.path, ".")
	raw := FieldAt(source.Object, s.path)
	if raw == nil {
		if s.fallback == nil {
			return result, nil
		}
		location, sel := "implicit select", labels.Everything()
		if FieldAt(source.Object, s.fallback) != nil {
			location = strings.Join(s.fallback, ".")
			set, _, err := unstructured.NestedStringMap(source.Object, s.fallback...)
			if err != nil {
				return result, fmt.Errorf("%s must contain label pairs", s.FallbackLabels)
			}
			sel, err = labels.ValidatedSelectorFromSet(set)
			if err != nil {
				return result, err
			}
		}
		result.rules = []orderedRule{{location: location, include: true, labels: sel, namespaceLabels: labels.Everything()}}
		result.hasSelect = true
		return result, nil
	}
	if s.fallback != nil && FieldAt(source.Object, s.fallback) != nil {
		return result, fmt.Errorf("%s and %s cannot be set together", path, s.FallbackLabels)
	}
	items, ok := raw.([]any)
	if !ok {
		return result, fmt.Errorf("%s must be a list", path)
	}
	for i, item := range items {
		entry, ok := item.(map[string]any)
		if !ok || (entry["select"] != nil && entry["exclude"] != nil) {
			return result, fmt.Errorf("%s[%d] must contain one select or exclude", path, i)
		}
		action := "select"
		if entry["exclude"] != nil {
			action = "exclude"
		}
		if entry[action] == nil { // The operator emits no matcher for an empty entry.
			continue
		}
		location := fmt.Sprintf("%s[%d].%s", path, i, action)
		body, ok := entry[action].(map[string]any)
		if !ok {
			return result, fmt.Errorf("%s must be an object", location)
		}
		r, err := s.rule(body, location, action == "select")
		if err != nil {
			return result, fmt.Errorf("%s: %w", location, err)
		}
		result.rules = append(result.rules, r)
		result.hasSelect = result.hasSelect || r.include
		result.byMember = result.byMember || len(r.members) > 0
		result.needsFields = result.needsFields || slices.ContainsFunc(r.fields, func(f fieldChoice) bool { return !metadataFields(f.path) })
	}
	return result, nil
}

func (r orderedRule) matchesObject(data map[string]any, targetLabels labels.Set) bool {
	return r.labels.Matches(targetLabels) &&
		!slices.ContainsFunc(r.fields, func(f fieldChoice) bool { return !f.matches(data) })
}

// Excludes can only narrow the sources. If every select names namespaces,
// those namespace lists suffice even for a cluster-wide rule set.
func (p orderedRules) targetNamespaces(scope, local string) []string {
	if scope != "cluster" {
		return []string{local}
	}
	var names []string
	for _, r := range p.rules {
		if !r.include {
			continue
		}
		i := slices.IndexFunc(r.fields, func(f fieldChoice) bool {
			return len(f.patterns) == 0 && slices.Equal(f.path, []string{"metadata", "namespace"})
		})
		if i == -1 {
			return []string{metav1.NamespaceAll}
		}
		for _, ns := range r.fields[i].values {
			if len(validation.IsDNS1123Label(ns)) == 0 {
				names = append(names, ns)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// A member excluded by an earlier rule stays decided even if another member
// of the same target matches a later select.
func (p orderedRules) locations(ctx context.Context, q *Reader, edge *Association, target *unstructured.Unstructured) ([]string, error) {
	// An exclusion needs no Namespace lookup if no select can admit this object.
	targetLabels := labels.Set(target.GetLabels())
	if !slices.ContainsFunc(p.rules, func(r orderedRule) bool { return r.include && r.matchesObject(target.Object, targetLabels) }) {
		return nil, nil
	}
	pending := []string{""} // one decision for the whole object
	if p.byMember {
		m := edge.Ordered.Members
		members, err := q.Catalog.Scopes[edge.To][m.Scope].AllMembers(target.Object)
		if err != nil {
			return nil, err
		}
		pending = nil
		for _, member := range members {
			if name, ok := FieldAt(member.Data, m.path).(string); ok && name != "" {
				pending = append(pending, name)
			}
		}
	}
	var locations []string
	for _, r := range p.rules {
		if len(pending) == 0 {
			break
		}
		if !r.matchesObject(target.Object, targetLabels) {
			continue
		}
		var matched []string
		for _, name := range pending {
			if len(r.members) == 0 || slices.Contains(r.members, name) {
				matched = append(matched, name)
			}
		}
		if len(matched) == 0 {
			continue
		}
		if !r.namespaceLabels.Empty() {
			ns, err := q.Get(ctx, schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, "", target.GetNamespace(), false)
			if err != nil {
				return nil, fmt.Errorf("%s requires labels for Namespace/%s: %w", r.location, target.GetNamespace(), err)
			}
			if !r.namespaceLabels.Matches(labels.Set(ns.GetLabels())) {
				continue
			}
		}
		pending = slices.DeleteFunc(pending, func(name string) bool { return slices.Contains(matched, name) })
		if r.include {
			location := r.location
			if p.byMember {
				location += " → " + strings.Join(matched, ", ")
			}
			locations = append(locations, location)
		}
	}
	return locations, nil
}

func (q *Reader) relatedByOrderedSelector(ctx context.Context, obj *unstructured.Unstructured, step Step, full bool) ([]*unstructured.Unstructured, error) {
	edge := step.Edge
	ns := obj.GetNamespace()
	if edge.Ordered.Scope == "cluster" {
		ns = metav1.NamespaceAll
	}
	opts := metav1.ListOptions{Limit: q.ChunkSize}
	sources := []*unstructured.Unstructured{obj}
	targets := []*unstructured.Unstructured{obj}
	var err error
	if step.Reverse {
		sources, err = q.Selected(ctx, edge.From, ns, true, opts)
		if err != nil {
			return nil, err
		}
	}
	var result []*unstructured.Unstructured
	for _, source := range sources {
		p, err := edge.Ordered.read(source)
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %w", source.GetKind(), source.GetName(), err)
		}
		if !p.hasSelect {
			continue
		}
		if !step.Reverse {
			targets = nil
			for _, namespace := range p.targetNamespaces(edge.Ordered.Scope, source.GetNamespace()) {
				items, err := q.Selected(ctx, edge.To, namespace, full || p.byMember || p.needsFields, opts)
				if err != nil {
					return nil, err
				}
				targets = append(targets, items...)
			}
		} else if p.byMember || p.needsFields {
			targets[0], err = q.WithFields(ctx, obj)
			if err == nil && targets[0] == nil {
				return nil, nil
			}
		}
		if err != nil {
			return nil, err
		}
		for _, target := range targets {
			locations, err := p.locations(ctx, q, edge, target)
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", source.GetKind(), source.GetName(), err)
			}
			if len(locations) == 0 {
				continue
			}
			if q.SelectorLocations != nil {
				for _, location := range locations {
					q.noteSelector(edge, source, target, location)
				}
			}
			if step.Reverse {
				result = append(result, source)
			} else {
				result = append(result, target)
			}
		}
	}
	return result, nil
}
