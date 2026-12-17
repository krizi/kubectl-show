package orm

import (
	"fmt"
	"slices"
	"strings"
	"text/template"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/jsonpath"
)

type KindSpec struct {
	APIVersion string `json:"apiVersion" yaml:"apiVersion"`
	Kind       string `json:"kind" yaml:"kind"`
}

func (k KindSpec) GVK() (schema.GroupVersionKind, error) {
	gv, err := schema.ParseGroupVersion(k.APIVersion)
	if err != nil || gv.String() != k.APIVersion || len(validation.IsDNS1035Label(gv.Version)) != 0 ||
		(gv.Group != "" && len(validation.IsDNS1123Subdomain(gv.Group)) != 0) ||
		len(validation.IsDNS1035Label(strings.ToLower(k.Kind))) != 0 {
		return schema.GroupVersionKind{}, fmt.Errorf("expected apiVersion and kind, got %q, %q", k.APIVersion, k.Kind)
	}
	return gv.WithKind(k.Kind), nil
}

type ResourceSpec struct {
	Model     *EntitySpec
	Resource  KindSpec             `yaml:"resource"`
	Versions  []string             `yaml:"versions"`
	Render    string               `yaml:"render"`
	Virtual   *virtualSpec         `yaml:"virtual"`
	Scopes    map[string]scopeSpec `yaml:"scopes"`
	Relations []RelationSpec       `yaml:"relations"`
}

type TargetGroupKind struct {
	Group string `yaml:"group"`
	Kind  string `yaml:"kind"`
}

type relationType struct {
	KindSpec      `yaml:",inline"`
	OneOf         []KindSpec        `yaml:"oneOf"`
	Any           bool              `yaml:"any"`
	ExcludeGroups []string          `yaml:"excludeGroups"`
	MatchKinds    []TargetGroupKind `yaml:"matchKinds"`
	Subresource   string            `yaml:"subresource"`
}

func (t relationType) specified() bool {
	return t.Kind != "" || t.APIVersion != "" || t.Any || t.OneOf != nil || t.ExcludeGroups != nil || t.MatchKinds != nil || t.Subresource != ""
}

type RelationSpec struct {
	Reciprocal         *reciprocalSpec        `yaml:"reciprocal"`
	Inverse            string                 `yaml:"inverse"`
	Cardinality        string                 `yaml:"cardinality"`
	Steps              []string               `yaml:"steps"`
	Produces           *producerSpec          `yaml:"produces"`
	ID                 string                 `yaml:"id"`
	Label              string                 `yaml:"label"`
	SourceVersions     []string               `yaml:"sourceVersions"`
	Via                string                 `yaml:"via"`
	Path               string                 `yaml:"path"`
	Property           string                 `yaml:"property"`
	ReferencedProperty string                 `yaml:"referencedProperty"`
	Paths              []string               `yaml:"paths"`
	From               string                 `yaml:"from"`
	Bind               *BindingSpec           `yaml:"bind"`
	NameTemplate       string                 `yaml:"nameTemplate"`
	WhenAny            map[string]string      `yaml:"whenAny"`
	Namespaces         *selectorNamespaceSpec `yaml:"namespaces"`
	Match              []fieldPairSpec        `yaml:"match"`
	Within             *relationDomainSpec    `yaml:"within"`
	SelectorLabels     *selectorLabelConfig   `yaml:"selectorLabels"`
	Rules              *orderedSelector       `yaml:"rules"`
	Selects            *targetCollectionSpec  `yaml:"selects"`
	RequireMembers     []targetCollectionSpec `yaml:"requireMembers,omitempty"`
	NameFormat         string                 `yaml:"nameFormat"`
	ExplicitOnly       bool                   `yaml:"explicitOnly"`
	EmptyMatchesAll    bool                   `yaml:"emptyMatchesAll"`
	MatchAllWhenEmpty  []string               `yaml:"matchAllWhenEmpty"`
	To                 relationType           `yaml:"to"`
	Defaults           struct {
		Kind             string `yaml:"kind"`
		Group            string `yaml:"group"`
		GroupWhenOmitted string `yaml:"groupWhenOmitted"`
	} `yaml:"defaults"`
}

// One edge represents one possible source and target kind. An objectRef with
// several target kinds shares its compiled path across those edges.
type Association struct {
	Reciprocal                               *reciprocalBinding
	PropertyRef                              *propertyReference
	Inverse, Cardinality                     string
	Steps                                    []string
	produces                                 *objectProducer
	fields                                   []string // original reference paths for CI diagnostics
	TemplateScope                            *RowScope
	From, To                                 schema.GroupVersionKind
	SourceVersions                           []string
	ID, Label, Via                           string
	Paths                                    []*jsonpath.JSONPath
	DefaultGroup, DefaultKind                string
	preserveEmptyGroup                       bool
	DNSName                                  bool
	MetadataOnly                             bool
	AnyTarget, ExplicitOnly, EmptyMatchesAll bool
	ExcludeGroups                            []string
	MatchKinds                               []TargetGroupKind
	Subresource                              string
	Scope                                    *RowScope
	Bind                                     *referenceBinding
	nameTemplate                             *template.Template
	whenAny                                  []referenceCondition
	Namespaces                               *SelectorNamespaces
	FieldMatch                               *fieldMatch
	selectorLabels                           *selectorLabelConfig
	SelectorPaths                            []SelectorPath
	Ordered                                  *orderedSelector
	selects                                  *targetCollection
	requiredMembers                          []*targetCollection
	matchAllWhenEmpty                        [][]string
	Children                                 *VirtualResource
	projectionSource                         bool
	// Several independently named relations may connect the same two kinds.
	// Their union is one step in the query's sequence of kinds.
	Variants       []*Association
	filePath       []Step // hidden object path alongside a direct reference in a manifest
	namedSelection bool   // an explicitly requested edge cannot be bypassed by a file shortcut
	// Automatic intermediate steps union only variants usable in an inferred path.
	implicit *Association
}

type RelationCatalog map[schema.GroupVersionKind][]*Association

func (e *Association) supportsVersion(version string) bool {
	return len(e.SourceVersions) == 0 || slices.Contains(e.SourceVersions, version)
}

func (rels RelationCatalog) ForKind(kind schema.GroupVersionKind) []*Association {
	var usable []*Association
	for _, edge := range rels[kind] {
		if edge.supportsVersion(kind.Version) {
			usable = append(usable, edge)
		}
	}
	return usable
}

func (rels RelationCatalog) hasKind(kind schema.GroupVersionKind) bool {
	if _, declared := rels[kind]; declared {
		return true
	}
	for _, outgoing := range rels {
		for _, edge := range outgoing {
			if edge.To == kind {
				return true
			}
		}
	}
	return false
}

func (s RelationSpec) Compile(from schema.GroupVersionKind, scopes map[string]*RowScope) ([]*Association, error) {
	edge := Association{
		From: from, ID: s.ID, Label: s.Label, Via: s.Via, SourceVersions: s.SourceVersions, DefaultKind: s.Defaults.Kind, DefaultGroup: s.Defaults.Group,
		MetadataOnly: true, AnyTarget: s.To.Any, ExplicitOnly: s.ExplicitOnly || s.To.Any, DNSName: s.NameFormat != "",
		EmptyMatchesAll: s.EmptyMatchesAll, ExcludeGroups: s.To.ExcludeGroups, MatchKinds: s.To.MatchKinds, Subresource: s.To.Subresource,
	}
	edge.Inverse, edge.Cardinality, edge.Steps = s.Inverse, s.Cardinality, s.Steps
	if s.Reciprocal != nil {
		binding, err := s.Reciprocal.compile(s)
		if err != nil {
			return nil, err
		}
		edge.Reciprocal = binding
	}
	if edge.Cardinality == "" {
		edge.Cardinality = "many-to-many"
	}
	if s.Cardinality != "" && !slices.Contains([]string{"one-to-one", "one-to-many", "many-to-one", "many-to-many"}, s.Cardinality) {
		return nil, fmt.Errorf("invalid cardinality %q", s.Cardinality)
	}
	if s.Produces != nil {
		if s.Via != "nameRef" || s.To.Any || len(s.To.OneOf) > 0 {
			return nil, fmt.Errorf("produces requires a nameRef with a fixed target")
		}
		producer, err := s.Produces.compile()
		if err != nil {
			return nil, fmt.Errorf("produces: %w", err)
		}
		edge.produces = producer
	}
	if len(s.Steps) > 0 && s.Via != "relationPath" {
		return nil, fmt.Errorf("steps requires relationPath")
	}
	if s.Defaults.GroupWhenOmitted != "" {
		if s.Defaults.Group != "" {
			return nil, fmt.Errorf("choose defaults.group or defaults.groupWhenOmitted")
		}
		edge.DefaultGroup, edge.preserveEmptyGroup = s.Defaults.GroupWhenOmitted, true
	}
	if s.NameFormat != "" && (s.NameFormat != "dns-subdomain" || s.Via != "nameRef" && s.Via != "objectRef") {
		return nil, fmt.Errorf("nameFormat supports dns-subdomain on nameRef and objectRef")
	}
	if s.EmptyMatchesAll && s.Via != "labelSelector" {
		return nil, fmt.Errorf("emptyMatchesAll requires labelSelector")
	}
	if s.SelectorLabels != nil {
		if s.Via != "labelSelector" || s.Namespaces != nil || len(s.MatchAllWhenEmpty) != 0 {
			return nil, fmt.Errorf("selectorLabels requires a labelSelector with its own paths and namespace scope")
		}
		if err := s.SelectorLabels.compile(); err != nil {
			return nil, err
		}
		edge.selectorLabels = s.SelectorLabels
	}
	for _, field := range s.MatchAllWhenEmpty {
		path, err := staticFieldPath(field)
		if s.Via != "labelSelector" || err != nil || len(path) == 0 {
			return nil, fmt.Errorf("matchAllWhenEmpty requires labelSelector and field paths")
		}
		edge.matchAllWhenEmpty = append(edge.matchAllWhenEmpty, path)
		edge.MetadataOnly = edge.MetadataOnly && MetadataField(field)
	}
	if s.Namespaces != nil {
		if s.Via != "labelSelector" && s.Via != "fieldMatch" {
			return nil, fmt.Errorf("namespaces requires labelSelector or fieldMatch")
		}
		ns, err := s.Namespaces.compile()
		if err != nil {
			return nil, err
		}
		edge.Namespaces, edge.MetadataOnly = ns, false
	}
	if s.Selects != nil {
		if s.Via != "objectRef" {
			return nil, fmt.Errorf("selects requires an objectRef")
		}
		collection, err := s.Selects.compile()
		if err != nil {
			return nil, err
		}
		edge.selects = collection
	}
	for _, rule := range s.RequireMembers {
		if !readsReferences(&edge) {
			return nil, fmt.Errorf("requireMembers requires a named or object reference")
		}
		collection, err := rule.compile()
		if err != nil {
			return nil, fmt.Errorf("requireMembers: %w", err)
		}
		edge.requiredMembers = append(edge.requiredMembers, collection)
	}
	if s.NameTemplate != "" {
		if s.Via != "nameRef" || s.Bind != nil || s.Path != "" || s.Paths != nil {
			return nil, fmt.Errorf("nameTemplate requires a nameRef without bind, path or paths")
		}
		t, err := template.New(s.ID).Option("missingkey=default").Parse(s.NameTemplate)
		if err != nil {
			return nil, fmt.Errorf("nameTemplate: %w", err)
		}
		edge.nameTemplate, edge.MetadataOnly = t, false
	}
	if s.WhenAny != nil {
		if len(s.WhenAny) == 0 || (s.Via != "objectRef" && s.Via != "nameRef") || s.Bind != nil {
			return nil, fmt.Errorf("whenAny requires field-value pairs on an unbound nameRef or objectRef")
		}
		for field, value := range s.WhenAny {
			path, err := staticFieldPath(field)
			if err != nil || len(path) == 0 {
				return nil, fmt.Errorf("whenAny: expected a field path, got %q", field)
			}
			edge.whenAny = append(edge.whenAny, referenceCondition{path, value})
			edge.MetadataOnly = edge.MetadataOnly && metadataFields(path)
		}
	}
	if s.To.Any && (s.Via != "objectRef" || s.To.KindSpec != (KindSpec{}) || s.To.OneOf != nil || edge.DefaultKind != "" || edge.DefaultGroup != "") {
		return nil, fmt.Errorf("to.any requires an objectRef with its target identity supplied by the reference")
	}
	if (len(s.To.ExcludeGroups) > 0 || len(s.To.MatchKinds) > 0 || s.To.Subresource != "") && !s.To.Any {
		return nil, fmt.Errorf("target filters require to.any")
	}
	if s.To.Subresource != "" && len(validation.IsDNS1035Label(s.To.Subresource)) != 0 {
		return nil, fmt.Errorf("invalid API subresource %q", s.To.Subresource)
	}
	for _, group := range s.To.ExcludeGroups {
		if group != "" && len(validation.IsDNS1123Subdomain(group)) != 0 {
			return nil, fmt.Errorf("invalid API group %q in to.excludeGroups", group)
		}
	}
	for _, target := range s.To.MatchKinds {
		if len(validation.IsDNS1035Label(strings.ToLower(target.Kind))) != 0 ||
			target.Group != "" && len(validation.IsDNS1123Subdomain(target.Group)) != 0 {
			return nil, fmt.Errorf("invalid API group or kind in to.matchKinds")
		}
	}
	targets := []KindSpec{s.To.KindSpec}
	if s.To.OneOf != nil {
		if s.Via != "objectRef" || s.To.KindSpec != (KindSpec{}) || len(s.To.OneOf) == 0 {
			return nil, fmt.Errorf("to.oneOf needs one or more objectRef target kinds and cannot be combined with a fixed target")
		}
		targets = s.To.OneOf
	}
	if s.Via != "objectRef" && (edge.DefaultKind != "" || edge.DefaultGroup != "") {
		return nil, fmt.Errorf("defaults apply to objectRef")
	}
	if (edge.DefaultKind != "" && len(validation.IsDNS1035Label(strings.ToLower(edge.DefaultKind))) != 0) ||
		(edge.DefaultGroup != "" && len(validation.IsDNS1123Subdomain(edge.DefaultGroup)) != 0) {
		return nil, fmt.Errorf("invalid kind or group for objectRef defaults")
	}
	if s.From != "" {
		edge.Scope = scopes[s.From]
		if edge.Scope == nil {
			return nil, fmt.Errorf("unknown scope %q", s.From)
		}
		if s.Bind == nil {
			return nil, fmt.Errorf("from requires a nameRef with bind")
		}
	}
	if s.Bind != nil && (s.Via != "nameRef" || s.Path != "" || s.Paths != nil) {
		return nil, fmt.Errorf("bind selects a nameRef and cannot be combined with path or paths")
	}
	paths := s.Paths
	if s.Rules != nil && s.Via != "orderedSelector" {
		return nil, fmt.Errorf("rules requires orderedSelector")
	}
	if s.Via != "fieldMatch" && (s.Match != nil || s.Within != nil) {
		return nil, fmt.Errorf("match and within require fieldMatch")
	}
	if s.ReferencedProperty != "" && s.Via != "propertyRef" {
		return nil, fmt.Errorf("referencedProperty requires propertyRef")
	}
	switch s.Via {
	case "propertyRef":
		if s.Property == "" || s.Path != "" || s.Paths != nil || s.Bind != nil || s.To.Any || s.To.OneOf != nil {
			return nil, fmt.Errorf("propertyRef needs a source property and a fixed target")
		}
		dest := s.ReferencedProperty
		if dest == "" {
			dest = "id"
		}
		edge.PropertyRef = &propertyReference{source: s.Property, target: dest}
		edge.MetadataOnly = false
	case "relationPath":
		if len(s.Steps) == 0 {
			return nil, fmt.Errorf("relationPath needs named steps")
		}
	case "nodeAffinity":
		if s.To.Kind != "Node" || s.To.APIVersion != "v1" || from.Kind != "Pod" || from.Group != "" {
			return nil, fmt.Errorf("nodeAffinity connects Pod to Node")
		}
	case "scopeMembers":
		edge.TemplateScope = scopes[s.Path]
		if edge.TemplateScope == nil || s.To.APIVersion != "virtual/v1" {
			return nil, fmt.Errorf("scopeMembers requires a named scope and virtual target")
		}
	case "orderedSelector":
		if s.Rules == nil || s.Path == "" || s.Paths != nil {
			return nil, fmt.Errorf("orderedSelector requires path and rules")
		}
		if err := s.Rules.compile(s.Path); err != nil {
			return nil, err
		}
		edge.Ordered, edge.MetadataOnly = s.Rules, false
	case "fieldMatch":
		if s.Path != "" || s.Paths != nil || s.Within != nil && s.Namespaces != nil {
			return nil, fmt.Errorf("fieldMatch takes its fields from match and its scope from either namespaces or within")
		}
		m, err := compileFieldMatch(s.Match, s.Within)
		if err != nil {
			return nil, err
		}
		edge.FieldMatch, edge.MetadataOnly = m, false
	case "controllerOwner":
		if s.Path != "" || s.Paths != nil {
			return nil, fmt.Errorf("controllerOwner reads metadata.ownerReferences and takes no path")
		}
	case "nameRef", "objectRef", "labelSelector":
		if edge.nameTemplate != nil {
			break
		}
		if s.Bind != nil {
			bind, err := s.Bind.Compile()
			if err != nil {
				return nil, err
			}
			edge.Bind = bind
			if edge.Scope != nil {
				edge.MetadataOnly = edge.Scope.metadataOnly && bind.fallbackMetadataOnly()
			} else {
				edge.MetadataOnly = bind.metadataOnly(false)
			}
			break
		}
		if s.Path != "" {
			if s.Paths != nil {
				return nil, fmt.Errorf("choose path or paths")
			}
			paths = []string{s.Path}
		}
		if len(paths) == 0 && len(edge.matchAllWhenEmpty) > 0 {
			break
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("%s needs a reference path", s.Via)
		}
		if s.Via == "objectRef" && len(paths) != 1 {
			return nil, fmt.Errorf("%s needs exactly one reference path", s.Via)
		}
	default:
		return nil, fmt.Errorf("unknown relation via %q", s.Via)
	}
	edge.fields = paths
	for _, field := range paths {
		if strings.TrimSpace(field) == "" {
			return nil, fmt.Errorf("empty relation path")
		}
		if s.Via == "labelSelector" {
			path, err := CompileSelectorPath(s.ID, field)
			if err != nil {
				return nil, err
			}
			edge.SelectorPaths = append(edge.SelectorPaths, path)
			edge.MetadataOnly = edge.MetadataOnly && MetadataField(field)
			continue
		}
		p := jsonpath.New(s.ID).AllowMissingKeys(true)
		if err := p.Parse("{" + NormalizePath(field) + "}"); err != nil {
			return nil, fmt.Errorf("path %q: %w", field, err)
		}
		edge.MetadataOnly = edge.MetadataOnly && MetadataField(field)
		edge.Paths = append(edge.Paths, p)
		if s.Via == "objectRef" {
			fields, _ := staticFieldPath(field)
			edge.projectionSource = slices.Equal(fields, []string{"sourceRef"})
		}
	}
	var edges []*Association
	if s.To.Any {
		return []*Association{&edge}, nil
	}
	seen := make(map[schema.GroupVersionKind]bool)
	for _, target := range targets {
		to, err := target.GVK()
		if err != nil {
			return nil, err
		}
		if seen[to] {
			return nil, fmt.Errorf("duplicate target %s", to)
		}
		seen[to] = true
		e := edge
		e.To = to
		if e.selects != nil && !e.selects.appliesTo(to) {
			e.selects = nil
		}
		edges = append(edges, &e)
	}
	for _, rule := range append(slices.Clone(edge.requiredMembers), edge.selects) {
		if rule != nil {
			for _, kind := range rule.targets {
				if !seen[kind] {
					return nil, fmt.Errorf("forTargets includes undeclared relation target %s", kind)
				}
			}
		}
	}
	return edges, nil
}

func (e *Association) acceptsName(name string) bool {
	return !e.DNSName || len(validation.IsDNS1123Subdomain(name)) == 0
}

func (c *Catalog) AddResource(from schema.GroupVersionKind, def ResourceSpec, source string) error {
	if c.RelationsByKind == nil {
		c.RelationsByKind = make(RelationCatalog)
		c.Scopes = make(map[schema.GroupVersionKind]map[string]*RowScope)
	}
	if _, exists := c.Resources[from]; exists && !def.DefinesRules() {
		return nil
	}
	if err := c.RegisterDefinition(from, def); err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	if def.Virtual != nil {
		if from.Group != VirtualGroup || len(def.Versions) != 0 {
			return fmt.Errorf("%s: virtual resources belong to the %q group and declare one version", source, VirtualGroup)
		}
		if c.Virtual == nil {
			c.Virtual = make(map[schema.GroupVersionKind]*VirtualResource)
		}
		c.Virtual[from] = &VirtualResource{Kind: from, Spec: *def.Virtual, file: source}
	} else if from.Group == VirtualGroup && c.Virtual[from] == nil {
		return fmt.Errorf("%s: a resource in the %q group needs a virtual definition", source, VirtualGroup)
	}
	scopes, err := CompileScopes(c.Scopes[from], def.Scopes)
	if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	ids := make(map[string]bool)
	inheritedIDs := make(map[string]string)
	for _, edge := range c.RelationsByKind[from] {
		inheritedIDs[AssociationKey(edge.ID)] = edge.ID
	}
	var edges []*Association
	for _, rel := range def.Relations {
		// An overlay may use the public property name. Preserve the catalog
		// ID used by existing check policies, projections and named selectors.
		if id, ok := inheritedIDs[AssociationKey(rel.ID)]; ok {
			rel.ID = id
		}
		if rel.ID == "" || strings.TrimSpace(rel.ID) != rel.ID || ids[rel.ID] {
			return fmt.Errorf("%s: relations require unique nonempty ids, got %q", source, rel.ID)
		}
		ids[rel.ID] = true
		for _, version := range rel.SourceVersions {
			source := from.GroupKind().WithVersion(version)
			if c.Resources[source].Definition != from {
				return fmt.Errorf("%s: relation %q refers to undeclared source version %q", source, rel.ID, version)
			}
		}
		if rel.Property != "" && rel.Via != "propertyRef" {
			model := c.models[from]
			if model == nil || model.Properties[rel.Property] == nil {
				return fmt.Errorf("%s: %s.%s: unknown property %q", source, from.Kind, rel.ID, rel.Property)
			}
			p := model.Properties[rel.Property]
			if rel.Via != "nameRef" || rel.Path != "" || len(rel.Paths) > 0 || rel.From != "" || rel.Bind != nil || rel.NameTemplate != "" || p.Kind != "string" {
				return fmt.Errorf("%s: %s.%s: join.property requires a single string nameRef on the source entity", source, from.Kind, rel.ID)
			}
			rel.Path = p.Path
		}
		next, err := rel.Compile(from, scopes)
		if err != nil {
			return fmt.Errorf("%s: relation %q: %w", source, rel.ID, err)
		}
		edges = append(edges, next...)
	}
	// As with units, a local catalog can add a relation or replace one by ID.
	for _, inherited := range c.RelationsByKind[from] {
		if ids[inherited.ID] {
			continue
		}
		if inherited.Scope != nil && inherited.Scope != scopes[inherited.Scope.Name] {
			edge := *inherited
			edge.Scope = scopes[inherited.Scope.Name]
			edge.MetadataOnly = edge.Scope.metadataOnly && edge.Bind.fallbackMetadataOnly()
			inherited = &edge
		}
		if inherited.TemplateScope != nil && inherited.TemplateScope != scopes[inherited.TemplateScope.Name] {
			edge := *inherited
			edge.TemplateScope = scopes[inherited.TemplateScope.Name]
			inherited = &edge
		}
		edges = append(edges, inherited)
	}
	c.Scopes[from] = scopes
	c.RelationsByKind[from] = edges
	return nil
}
