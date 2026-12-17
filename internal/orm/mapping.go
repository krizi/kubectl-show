package orm

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"

	_ "embed"
)

func (ref KindSpec) DisplayKind() (schema.GroupVersionKind, error) {
	if ref == (KindSpec{APIVersion: "*", Kind: "*"}) {
		return schema.GroupVersionKind{}, nil
	}
	return ref.GVK()
}

type EntitySpec struct {
	Name         string                  `yaml:"name"`
	Source       KindSpec                `yaml:"source"`
	PodSpecPath  string                  `yaml:"podSpecPath"`
	ID           []string                `yaml:"id"`
	Properties   map[string]propertySpec `yaml:"properties"`
	Associations []associationSpec       `yaml:"associations"`
	Versions     []string                `yaml:"versions"`
	Render       string                  `yaml:"render"`
	Scopes       map[string]scopeSpec    `yaml:"scopes"`
	Virtual      *virtualSpec            `yaml:"virtual"`
}

//go:embed podspec.yaml
var podSpecYAML string

var workloadMapping = sync.OnceValues(func() (EntitySpec, error) {
	var spec EntitySpec
	d := yaml.NewDecoder(strings.NewReader(podSpecYAML))
	d.KnownFields(true)
	err := d.Decode(&spec)
	return spec, err
})

// Shared PodSpec defaults go underneath authored scopes and associations.
// Bindings and scopeMembers refer to named scopes, independent of the root.
func (def *ResourceSpec) IncludePodSpec(root string, names map[string]schema.GroupVersionKind) error {
	shared, err := workloadMapping()
	if err != nil {
		return err
	}
	rebase := func(path string, paths []string) (string, []string) {
		if path != "" {
			path = root + path
		}
		paths = slices.Clone(paths)
		for i := range paths {
			paths[i] = root + paths[i]
		}
		return path, paths
	}
	if def.Scopes == nil {
		def.Scopes = make(map[string]scopeSpec)
	}
	for name, scope := range shared.Scopes {
		if _, overridden := def.Scopes[name]; overridden {
			continue
		}
		if scope.Under == "" {
			scope.Path, scope.Paths = rebase(scope.Path, scope.Paths)
		}
		def.Scopes[name] = scope
	}
	for _, assoc := range shared.Associations {
		key := AssociationKey(assoc.Name)
		if i := slices.IndexFunc(def.Relations, func(r RelationSpec) bool { return AssociationKey(r.ID) == key }); i >= 0 {
			def.Relations[i].ID = assoc.Name
			continue
		}
		if assoc.Join.From == "" && assoc.Join.Via != "scopeMembers" {
			assoc.Join.Path, assoc.Join.Paths = rebase(assoc.Join.Path, assoc.Join.Paths)
		}
		rel, err := assoc.relation(assoc.Name, names)
		if err != nil {
			return err
		}
		def.Relations = append(def.Relations, rel)
	}
	return nil
}

type associationSpec struct {
	Reciprocal *reciprocalSpec    `yaml:"reciprocal"`
	Name       string             `yaml:"name"`
	OneToOne   *associationTarget `yaml:"one-to-one"`
	ManyToOne  *associationTarget `yaml:"many-to-one"`
	OneToMany  *associationTarget `yaml:"one-to-many"`
	ManyToMany *associationTarget `yaml:"many-to-many"`
	Join       RelationSpec       `yaml:"join"`
	Inverse    string             `yaml:"inverse"`
	Produces   *producerSpec      `yaml:"produces"`
}

type associationTarget struct {
	Entity       string `yaml:"entity"`
	relationType `yaml:",inline"`
}

func (a associationSpec) relation(name string, names map[string]schema.GroupVersionKind) (RelationSpec, error) {
	rel := a.Join
	if rel.ID != "" || rel.Cardinality != "" || rel.Inverse != "" || rel.Produces != nil || rel.Reciprocal != nil || rel.To.specified() {
		return rel, fmt.Errorf("%s: put the target, cardinality, inverse, reciprocal and produces on the association", name)
	}
	rel.ID, rel.Inverse, rel.Produces = name, a.Inverse, a.Produces
	rel.Reciprocal = a.Reciprocal
	for _, shape := range []struct {
		cardinality string
		target      *associationTarget
	}{
		{"one-to-one", a.OneToOne}, {"many-to-one", a.ManyToOne},
		{"one-to-many", a.OneToMany}, {"many-to-many", a.ManyToMany},
	} {
		if shape.target == nil {
			continue
		}
		if rel.Cardinality != "" {
			return rel, fmt.Errorf("%s: choose exactly one association cardinality", name)
		}
		target := shape.target.relationType
		if alias := shape.target.Entity; alias != "" {
			if target.specified() {
				return rel, fmt.Errorf("%s: entity and API target cannot be combined", name)
			}
			kind, ok := names[strings.ToLower(alias)]
			if !ok {
				return rel, fmt.Errorf("%s: unknown target entity %q", name, alias)
			}
			target.KindSpec = KindSpec{kind.GroupVersion().String(), kind.Kind}
		}
		rel.To, rel.Cardinality = target, shape.cardinality
	}
	if rel.Cardinality == "" {
		return rel, fmt.Errorf("%s: missing association cardinality and target", name)
	}
	return rel, nil
}

// The source GVK identifies catalog overlays. The entity name is independently
// resolved in queries and association targets, including forward references.
func ResourceHeader(doc manifest.Document) (KindSpec, string, error) {
	var h struct {
		Resource *KindSpec
		Entity   *struct {
			Name   string
			Source KindSpec
		}
	}
	if err := json.Unmarshal(doc.Spec, &h); err != nil {
		return KindSpec{}, "", err
	}
	if h.Entity != nil {
		if h.Resource != nil {
			return KindSpec{}, "", fmt.Errorf("choose spec.entity or spec.resource")
		}
		if !IsIdentifier(h.Entity.Name) {
			return KindSpec{}, "", fmt.Errorf("invalid entity name %q", h.Entity.Name)
		}
		return h.Entity.Source, h.Entity.Name, nil
	}
	if h.Resource == nil {
		return KindSpec{}, "", fmt.Errorf("set spec.entity.source or spec.resource.apiVersion and spec.resource.kind in the Resource manifest")
	}
	return *h.Resource, "", nil
}

func DecodeResource(doc manifest.Document, names map[string]schema.GroupVersionKind) (ResourceSpec, error) {
	var def ResourceSpec
	var wire struct {
		ResourceSpec `yaml:",inline"`
		Entity       *EntitySpec `yaml:"entity"`
	}
	if err := doc.DecodeSpec(&wire); err != nil {
		return def, err
	}
	e := wire.Entity
	if e == nil {
		return wire.ResourceSpec, nil
	}
	legacy := wire.ResourceSpec
	if legacy.Resource != (KindSpec{}) || legacy.Render != "" || legacy.DefinesRules() {
		return def, fmt.Errorf("%s: put all Resource fields under spec.entity", doc.Location())
	}
	if e.PodSpecPath != "" {
		if fields, err := staticFieldPath(e.PodSpecPath); err != nil || len(fields) == 0 {
			return def, fmt.Errorf("%s: podSpecPath requires a field path, got %q", doc.Location(), e.PodSpecPath)
		}
		e.PodSpecPath = NormalizePath(e.PodSpecPath)
	}
	def = ResourceSpec{Resource: e.Source, Versions: e.Versions, Render: e.Render, Scopes: e.Scopes, Virtual: e.Virtual, Model: e}
	for _, assoc := range e.Associations {
		rel, err := assoc.relation(assoc.Name, names)
		if err != nil {
			return def, fmt.Errorf("%s: %w", doc.Location(), err)
		}
		def.Relations = append(def.Relations, rel)
	}
	return def, nil
}
