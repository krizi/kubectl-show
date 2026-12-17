package orm

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/jsonpath"
)

// A selector's position lets a view attach its results to the same list
// member that produced the rule, even when two rules have identical values.
type SelectorPath struct {
	members  RowScope
	fields   []string
	fallback *jsonpath.JSONPath
}

func CompileSelectorPath(id, raw string) (SelectorPath, error) {
	column, tail, err := CompileField(id, raw)
	if err == nil {
		if fields, err := staticFieldPath(tail); err == nil {
			return SelectorPath{members: RowScope{Name: id, Paths: [][]CollectionPath{column.Arrays}}, fields: fields}, nil
		}
	}
	// Arbitrary JSONPath filters keep their original query semantics. They
	// don't identify a structural tree position, so display them at the root.
	p := jsonpath.New(id).AllowMissingKeys(true)
	err = p.Parse("{" + NormalizePath(raw) + "}")
	return SelectorPath{fallback: p}, err
}

type selectorPosition struct {
	raw, owner any
	Trail      []ScopePosition
	Field      string
	tail       []string
}

func (p selectorPosition) Location() string {
	var fields []string
	for _, step := range p.Trail {
		fields = append(fields, step.Path.Fields...)
		fields[len(fields)-1] += "[" + strconv.Itoa(step.Index) + "]"
	}
	return strings.Join(append(fields, p.tail...), ".")
}

func (p SelectorPath) positions(root map[string]any) ([]selectorPosition, error) {
	var positions []selectorPosition
	if p.fallback != nil {
		groups, err := p.fallback.FindResults(root)
		if err != nil {
			return nil, err
		}
		for _, group := range groups {
			for _, v := range group {
				if v.IsValid() && v.Interface() != nil {
					positions = append(positions, selectorPosition{raw: v.Interface(), owner: root})
				}
			}
		}
		return positions, nil
	}
	members, err := p.members.members(root)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		if raw := FieldAt(m.Data, p.fields); raw != nil {
			pos := selectorPosition{raw: raw, owner: m.Data, Trail: m.Trail, tail: p.fields}
			if n := len(p.fields); n != 0 {
				pos.owner, pos.Field = FieldAt(m.Data, p.fields[:n-1]), p.fields[n-1]
			}
			positions = append(positions, pos)
		}
	}
	return positions, nil
}

// The catalog maps nonstandard label keys onto Kubernetes labels, Namespace
// metadata or target fields. Selectors without mappings use Kubernetes labels.
type selectorLabelConfig struct {
	StripPrefixes         []string                      `yaml:"stripPrefixes"`
	UnavailablePrefixes   []string                      `yaml:"unavailablePrefixes"`
	NamespaceKeys         []string                      `yaml:"namespaceKeys"`
	NamespaceLabelsPrefix string                        `yaml:"namespaceLabelsPrefix"`
	Scope                 string                        `yaml:"scope"`
	NamespaceField        string                        `yaml:"namespaceField"`
	ByValue               map[string]string             `yaml:"byValue"`
	Fields                map[string]selectorLabelField `yaml:"fields"`
	namespacePath         []string
	valueSelectors        map[string]*metav1.LabelSelector
}

type selectorLabelField struct {
	Path    string   `yaml:"path"`
	Paths   []string `yaml:"paths"`
	Default *string  `yaml:"default"`
	fields  [][]string
}

func (c *selectorLabelConfig) compile() error {
	switch c.Scope {
	case "", "source", "selector", "cluster":
	default:
		return fmt.Errorf("selectorLabels.scope must be source, selector or cluster")
	}
	if c.NamespaceField != "" {
		p, err := staticFieldPath(c.NamespaceField)
		if err != nil || len(p) == 0 {
			return fmt.Errorf("selectorLabels.namespaceField requires a field path")
		}
		c.namespacePath = p
	}
	for _, prefix := range slices.Concat(c.StripPrefixes, c.UnavailablePrefixes) {
		if prefix == "" {
			return fmt.Errorf("selectorLabels prefixes must be nonempty")
		}
	}
	for key, f := range c.Fields {
		paths := f.Paths
		if f.Path != "" && paths == nil {
			paths = []string{f.Path}
		} else if f.Path != "" || len(paths) == 0 {
			return fmt.Errorf("selectorLabels.fields[%q] requires either path or paths", key)
		}
		if len(validation.IsQualifiedName(key)) != 0 {
			return fmt.Errorf("selectorLabels.fields: invalid label key %q", key)
		}
		f.fields = nil
		for _, raw := range paths {
			p, err := staticFieldPath(raw)
			if err != nil || len(p) == 0 {
				return fmt.Errorf("selectorLabels.fields[%q]: invalid field path %q", key, raw)
			}
			f.fields = append(f.fields, p)
		}
		if f.Default != nil && len(validation.IsValidLabelValue(*f.Default)) != 0 {
			return fmt.Errorf("selectorLabels.fields[%q].default must be a label value", key)
		}
		c.Fields[key] = f
	}
	if c.ByValue != nil {
		if len(c.ByValue) == 0 {
			return fmt.Errorf("selectorLabels.byValue requires at least one value")
		}
		c.valueSelectors = make(map[string]*metav1.LabelSelector, len(c.ByValue))
		for value, expression := range c.ByValue {
			selector, err := metav1.ParseToLabelSelector(expression)
			if err != nil {
				return fmt.Errorf("selectorLabels.byValue[%q]: %w", value, err)
			}
			c.valueSelectors[value] = selector
		}
	}
	return nil
}

type selectorMatch struct {
	selectorPosition
	objects, names, namespaceLabels, fields labels.Selector
	namespace                               string
	Unavailable                             string
}

// Use the Kubernetes selector compiler for all four sets of conjunctive
// requirements. Equalities that normalize to the same key still both apply.
func (c *selectorLabelConfig) prepare(pos selectorPosition, spec *metav1.LabelSelector) (selectorMatch, error) {
	m := selectorMatch{selectorPosition: pos}
	if c == nil {
		var err error
		m.objects, err = metav1.LabelSelectorAsSelector(spec)
		return m, err
	}
	if len(c.namespacePath) > 0 {
		if value := FieldAt(pos.owner, c.namespacePath); value != nil {
			ns, ok := value.(string)
			if !ok || ns != "" && len(validation.IsDNS1123Label(ns)) != 0 {
				return m, fmt.Errorf("invalid selector namespace")
			}
			m.namespace = ns
		}
	}
	terms := slices.Clone(spec.MatchExpressions)
	for _, key := range slices.Sorted(maps.Keys(spec.MatchLabels)) {
		terms = append(terms, metav1.LabelSelectorRequirement{Key: key, Operator: metav1.LabelSelectorOpIn, Values: []string{spec.MatchLabels[key]}})
	}
	var objects, names, nsLabels, fields metav1.LabelSelector
	for _, term := range terms {
		for _, prefix := range c.StripPrefixes {
			if key, found := strings.CutPrefix(term.Key, prefix); found {
				term.Key = key
				break
			}
		}
		dest := &objects
		switch {
		case slices.Contains(c.NamespaceKeys, term.Key):
			dest, term.Key = &names, "name"
		case c.NamespaceLabelsPrefix != "" && strings.HasPrefix(term.Key, c.NamespaceLabelsPrefix):
			dest, term.Key = &nsLabels, strings.TrimPrefix(term.Key, c.NamespaceLabelsPrefix)
		case len(c.Fields[term.Key].fields) != 0:
			dest = &fields
		case strings.Contains(term.Key, ":") || slices.ContainsFunc(c.UnavailablePrefixes, func(p string) bool { return strings.HasPrefix(term.Key, p) }):
			m.Unavailable = term.Key
			return m, nil
		}
		dest.MatchExpressions = append(dest.MatchExpressions, term)
	}
	for _, part := range []struct {
		spec *metav1.LabelSelector
		into *labels.Selector
	}{
		{&objects, &m.objects}, {&names, &m.names}, {&nsLabels, &m.namespaceLabels}, {&fields, &m.fields},
	} {
		sel, err := metav1.LabelSelectorAsSelector(part.spec)
		if err != nil {
			return m, err
		}
		*part.into = sel
	}
	return m, nil
}

// A scalar source activates only the selector declared for that value.
func (c *selectorLabelConfig) sourceSelector(raw any) (*metav1.LabelSelector, error) {
	if c == nil || c.ByValue == nil {
		return readLabelSelector(raw)
	}
	value, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("expected a string for selectorLabels.byValue")
	}
	return c.valueSelectors[value], nil
}

// A flat map is also a selector, even if a label is literally named matchLabels.
func readLabelSelector(value any) (*metav1.LabelSelector, error) {
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a selector object")
	}
	flat := make(map[string]string, len(raw))
	for k, v := range raw {
		text, ok := v.(string)
		if !ok {
			var spec metav1.LabelSelector
			err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(raw, &spec, true)
			return &spec, err
		}
		flat[k] = text
	}
	return &metav1.LabelSelector{MatchLabels: flat}, nil
}

func (m selectorMatch) empty() bool {
	return m.Unavailable == "" && m.objects.Empty() && !hasTerms(m.names) && !hasTerms(m.namespaceLabels) && !hasTerms(m.fields)
}

func hasTerms(s labels.Selector) bool { return s != nil && !s.Empty() }

func (m selectorMatch) matchesNamespace(name string) bool {
	return !hasTerms(m.names) || m.names.Matches(labels.Set{"name": name})
}

func (m selectorMatch) namespaceCandidates() []string {
	reqs, _ := m.names.Requirements()
	for _, r := range reqs {
		if r.Operator() == selection.In {
			return slices.DeleteFunc(r.Values().List(), func(ns string) bool {
				return len(validation.IsDNS1123Label(ns)) != 0 || !m.matchesNamespace(ns)
			})
		}
	}
	return []string{metav1.NamespaceAll}
}

func (c *selectorLabelConfig) matchesFields(selector labels.Selector, obj map[string]any) bool {
	values := make(labels.Set)
	for key, f := range c.Fields {
		raw := f.value(obj)
		text, ok := raw.(string)
		if (raw == nil || ok && text == "") && f.Default != nil {
			text, ok = *f.Default, true
		}
		if ok {
			values[key] = text
		}
	}
	return selector.Matches(values)
}

func (f selectorLabelField) value(obj map[string]any) any {
	if f.Path != "" {
		return FieldAt(obj, f.fields[0])
	}
	for _, path := range f.fields {
		if s, ok := FieldAt(obj, path).(string); ok && s != "" {
			return s
		}
	}
	return nil
}
