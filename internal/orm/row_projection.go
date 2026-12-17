package orm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type RowSourceSpec struct {
	From    string         `yaml:"from"`
	Name    string         `yaml:"name"`
	Prefix  string         `yaml:"prefix"`
	Value   []RowValueSpec `yaml:"value"`
	Entries []RowValueSpec `yaml:"entries"`
}

type RowValueSpec struct {
	Relation     string  `yaml:"relation"`
	TargetPath   string  `yaml:"targetPath"`
	Decode       string  `yaml:"decode"`
	Path         string  `yaml:"path"`
	RootPathFrom string  `yaml:"rootPathFrom"`
	Literal      *string `yaml:"literal"`
	Default      *string `yaml:"default"`
	When         string  `yaml:"when"`
	Source       string  `yaml:"source"`
	SourceDetail string  `yaml:"sourceDetail"`
}

type RowProjection struct {
	Virtual      *VirtualResource
	Under        *RowScope
	Label        string
	mergeByName  bool
	sources      []rowSource
	MetadataOnly bool
}

type rowSource struct {
	scopeChain   []*RowScope
	name, prefix []string
	entries      bool
	values       []rowValue
}

type rowValue struct {
	spec                RowValueSpec
	field, when, detail []string
	edges               []*Association
	fullTarget          bool
}

func CompileRowProjection(spec ProjectionSpec, scopes map[string]*RowScope, edges []*Association) (*RowProjection, error) {
	if strings.TrimSpace(spec.Label) == "" || strings.ContainsFunc(spec.Label, unicode.IsControl) {
		return nil, fmt.Errorf("row group needs a printable label")
	}
	if spec.MergeBy != "" && spec.MergeBy != "name" {
		return nil, fmt.Errorf("rows %q: mergeBy must be name when set", spec.Label)
	}
	if len(spec.Sources) == 0 {
		return nil, fmt.Errorf("rows %q: define at least one source", spec.Label)
	}
	p := &RowProjection{Label: spec.Label, mergeByName: spec.MergeBy == "name", MetadataOnly: true}
	if spec.Under != "" {
		p.Under = scopes[spec.Under]
		if p.Under == nil {
			return nil, fmt.Errorf("rows %q: unknown scope %q", spec.Label, spec.Under)
		}
		p.MetadataOnly = p.Under.metadataOnly
	}
	for i, source := range spec.Sources {
		s, meta, err := compileRowSource(source, p.Under, scopes, edges)
		if err != nil {
			return nil, fmt.Errorf("rows %q source %d: %w", spec.Label, i+1, err)
		}
		p.sources = append(p.sources, s)
		p.MetadataOnly = p.MetadataOnly && meta
	}
	return p, nil
}

func compileRowSource(spec RowSourceSpec, owner *RowScope, scopes map[string]*RowScope, edges []*Association) (rowSource, bool, error) {
	s := rowSource{entries: spec.Entries != nil}
	from := owner
	if spec.From != "" {
		from = scopes[spec.From]
		if from == nil {
			return s, false, fmt.Errorf("unknown scope %q", spec.From)
		}
	}
	for scope := from; scope != owner; scope = scope.under {
		if scope == nil {
			return s, false, fmt.Errorf("scope %q is outside its row group", spec.From)
		}
		s.scopeChain = append(s.scopeChain, scope)
	}
	slices.Reverse(s.scopeChain)
	values := spec.Value
	if s.entries {
		if spec.Value != nil || spec.Name != "" {
			return s, false, fmt.Errorf("entries supplies its own names and values")
		}
		values = spec.Entries
	} else if spec.Name == "" {
		return s, false, fmt.Errorf("value needs a name path")
	} else if spec.Prefix != "" {
		return s, false, fmt.Errorf("prefix applies to entries")
	}
	if len(values) == 0 {
		return s, false, fmt.Errorf("define one or more value or entries alternatives")
	}
	var err error
	if spec.Name != "" {
		if s.name, err = staticFieldPath(spec.Name); err != nil {
			return s, false, fmt.Errorf("name: %w", err)
		}
	}
	if spec.Prefix != "" {
		if s.prefix, err = staticFieldPath(spec.Prefix); err != nil {
			return s, false, fmt.Errorf("prefix: %w", err)
		}
	}
	meta := from == nil || from.metadataOnly
	localMeta := usesMetadata(spec.Name, spec.Prefix)
	for _, value := range values {
		v, err := CompileRowValue(value, from, edges, s.entries)
		if err != nil {
			return s, false, err
		}
		s.values = append(s.values, v)
		// A path supplied by the object can address any part of its root.
		meta = meta && value.RootPathFrom == ""
		localMeta = localMeta && usesMetadata(value.Path, value.When, value.SourceDetail)
		for _, e := range v.edges {
			localMeta = localMeta && e.BindingMetadataOnly()
			meta = meta && e.Bind.fallbackMetadataOnly()
		}
	}
	return s, meta && (from != nil || localMeta), nil
}

func usesMetadata(paths ...string) bool {
	for _, raw := range paths {
		if raw != "" && !MetadataField(raw) {
			return false
		}
	}
	return true
}

func CompileRowValue(spec RowValueSpec, from *RowScope, edges []*Association, entries bool) (rowValue, error) {
	v := rowValue{spec: spec}
	var choices int
	for _, selected := range []bool{spec.Relation != "", spec.Path != "", spec.RootPathFrom != "", spec.Literal != nil} {
		if selected {
			choices++
		}
	}
	if choices != 1 {
		return v, fmt.Errorf("choose one of relation, path, rootPathFrom or literal")
	}
	if entries && spec.Relation == "" {
		return v, fmt.Errorf("entries needs a relation")
	}
	if spec.Default != nil && (spec.Literal != nil || spec.Relation != "") {
		return v, fmt.Errorf("default applies to path and rootPathFrom")
	}
	input := spec.Path
	if spec.RootPathFrom != "" {
		input = spec.RootPathFrom
	}
	if spec.Relation != "" {
		if spec.TargetPath == "" || spec.Source != "" || spec.SourceDetail != "" {
			return v, fmt.Errorf("relation %q requires targetPath and supplies its own source", spec.Relation)
		}
		if spec.Decode != "" && spec.Decode != "base64" {
			return v, fmt.Errorf("unknown decoder %q", spec.Decode)
		}
		input = spec.TargetPath
		v.fullTarget = !MetadataField(spec.TargetPath)
		for _, e := range edges {
			if e.ID != spec.Relation {
				continue
			}
			if e.Via == "controllerOwner" || e.Scope != from {
				return v, fmt.Errorf("relation %q must reference a target from the source's scope", spec.Relation)
			}
			if e.Via == "labelSelector" || e.AnyTarget {
				return v, fmt.Errorf("row projection for relation %q requires a named target and a configured target kind", spec.Relation)
			}
			if entries && e.Bind != nil && e.Bind.key != nil {
				return v, fmt.Errorf("entries cannot expand relation %q because it binds an individual key", spec.Relation)
			}
			v.edges = append(v.edges, e)
		}
		if len(v.edges) == 0 {
			return v, fmt.Errorf("unknown relation %q", spec.Relation)
		}
	} else if spec.TargetPath != "" || spec.Decode != "" {
		return v, fmt.Errorf("targetPath and decode require a relation")
	}
	var err error
	if input != "" {
		if v.field, err = staticFieldPath(input); err != nil {
			return v, err
		}
	}
	if spec.When != "" {
		if v.when, err = staticFieldPath(spec.When); err != nil {
			return v, fmt.Errorf("when: %w", err)
		}
	}
	if spec.SourceDetail != "" {
		if v.detail, err = staticFieldPath(spec.SourceDetail); err != nil {
			return v, fmt.Errorf("sourceDetail: %w", err)
		}
	}
	return v, nil
}

func (p *RowProjection) Rows(ctx context.Context, root *unstructured.Unstructured, owner any, reader ObjectGetter) ([]map[string]any, error) {
	var rows []map[string]any
	byName := make(map[string]int)
	add := func(name string, cell rowCell) {
		row := map[string]any{"name": name, "source": cell.source, "value": cell.Value}
		if cell.sourceRef != nil {
			row["sourceRef"] = cell.sourceRef
		}
		if p.mergeByName {
			if i, exists := byName[name]; exists {
				rows[i] = row
				return
			}
			byName[name] = len(rows)
		}
		rows = append(rows, row)
	}
	for _, source := range p.sources {
		members, err := source.members(owner)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			if err := source.project(ctx, root, member.Data, reader, add); err != nil {
				return nil, err
			}
		}
	}
	return rows, nil
}

func (s rowSource) members(owner any) ([]scopeMember, error) {
	members := []scopeMember{{Data: owner}}
	for _, scope := range s.scopeChain {
		var next []scopeMember
		for _, parent := range members {
			children, err := scope.members(parent.Data)
			if err != nil {
				return nil, err
			}
			next = append(next, children...)
		}
		members = next
	}
	return members, nil
}

type ProjectionSpec struct {
	Under   string          `yaml:"under"`
	Label   string          `yaml:"label"`
	MergeBy string          `yaml:"mergeBy"`
	Sources []RowSourceSpec `yaml:"sources"`
}
