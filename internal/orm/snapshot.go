package orm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/cli-runtime/pkg/resource"
)

// SourceOf identifies where the object came from and which object owns it.
func (s *Snapshot) SourceOf(obj *unstructured.Unstructured) (string, *metav1.OwnerReference) {
	if row := s.VirtualRows[obj]; row != nil {
		parent := row.Parent
		return "embedded in " + Label(parent), &metav1.OwnerReference{
			APIVersion: parent.GetAPIVersion(), Kind: parent.GetKind(), Name: parent.GetName(), UID: parent.GetUID(),
		}
	}
	owner := metav1.GetControllerOfNoCopy(obj)
	if origin, ok := s.origins[CacheKey(obj)]; ok {
		return origin.Description, owner
	}
	if s.Local != nil {
		return "manifest", owner
	}
	return "cluster", owner
}

type producerSpec struct {
	When *struct {
		Path    string
		Default string
		In      []string
	}
	Keys          string
	OpenKeys      string `yaml:"openKeys"`
	MergeWhen     string `yaml:"mergeWhen"`
	ImmutableKeys string `yaml:"immutableKeys"`
	SkipWhen      string `yaml:"skipWhen"`
}

type objectProducer struct {
	spec                               producerSpec
	field                              []string
	keys, open, merge, immutable, skip *template.Template
}

func (s producerSpec) compile() (*objectProducer, error) {
	p := &objectProducer{spec: s}
	if s.When != nil {
		var err error
		p.field, err = staticFieldPath(s.When.Path)
		if err != nil || len(p.field) == 0 || len(s.When.In) == 0 {
			return nil, errors.New("when requires a field path and a nonempty in list")
		}
	}
	for _, t := range []struct {
		name, src string
		dst       **template.Template
	}{{"keys", s.Keys, &p.keys}, {"openKeys", s.OpenKeys, &p.open}, {"mergeWhen", s.MergeWhen, &p.merge}, {"immutableKeys", s.ImmutableKeys, &p.immutable}, {"skipWhen", s.SkipWhen, &p.skip}} {
		if t.src == "" {
			continue
		}
		parsed, err := template.New(t.name).Option("missingkey=default").Parse(t.src)
		if err != nil {
			return nil, err
		}
		*t.dst = parsed
	}
	return p, nil
}

func renderProducer(t *template.Template, obj *unstructured.Unstructured) (string, error) {
	if t == nil {
		return "", nil
	}
	var b bytes.Buffer
	if err := t.Execute(&b, map[string]any{"Resource": obj.Object}); err != nil {
		return "", fmt.Errorf("cannot evaluate %s on %s", t.Name(), Label(obj))
	}
	return strings.TrimSpace(b.String()), nil
}

func producerBool(t *template.Template, obj *unstructured.Unstructured) (bool, error) {
	value, err := renderProducer(t, obj)
	switch value {
	case "", "false":
		return false, err
	case "true":
		return true, err
	default:
		return false, fmt.Errorf("%s must produce true or false", t.Name())
	}
}

type ObjectID struct {
	KindSpec  `yaml:",inline"`
	Namespace string `yaml:"namespace,omitempty"`
	Name      string `yaml:"name"`
}

func idOf(o *unstructured.Unstructured) ObjectID {
	return ObjectID{KindSpec{o.GetAPIVersion(), o.GetKind()}, o.GetNamespace(), o.GetName()}
}

func (id ObjectID) Label() string {
	if id.Namespace == "" {
		return id.Kind + "/" + id.Name
	}
	return id.Kind + "/" + id.Namespace + "/" + id.Name
}

func Label(o *unstructured.Unstructured) string { return idOf(o).Label() }

type providedObject struct {
	KindSpec `yaml:",inline"`
	Metadata struct {
		Name, Namespace string
		Labels          map[string]string
	}
	Keys []string
}

type missingRule struct {
	From     ObjectID
	Relation string
	To       ObjectID
	Reason   string
}

type checkPolicy struct {
	Provides     []providedObject
	AllowMissing []missingRule `yaml:"allowMissing"`
}

func readCheckPolicy(path string) (checkPolicy, error) {
	var p checkPolicy
	if path == "" {
		return p, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(&p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return p, fmt.Errorf("%s: expected one policy document", path)
	}
	for _, rule := range p.AllowMissing {
		for _, id := range []ObjectID{rule.From, rule.To} {
			if _, err := id.GVK(); err != nil || id.Name == "" {
				return p, fmt.Errorf("%s: allowMissing needs exact from and to identities", path)
			}
		}
		if rule.Relation == "" || strings.TrimSpace(rule.Reason) == "" {
			return p, fmt.Errorf("%s: allowMissing needs relation and reason", path)
		}
	}
	return p, nil
}

type objectOrigin struct {
	provided      bool
	mergeCreated  bool // a creating merge can share an identity with an ordinary producer
	immutableKeys bool
	Description   string
	keys          map[string]bool
	openKeys      bool
}

type projectedKeys struct {
	keys     map[string]bool
	openKeys bool
}

type Snapshot struct {
	*Reader
	versionedEdges  map[edgeVersion]*Association
	expanding       map[schema.GroupVersionKind]bool
	propertyIndexes map[propertyIndexKey]map[string][]*unstructured.Unstructured
	origins         map[ObjectCacheKey]objectOrigin
	mergedKeys      map[ObjectCacheKey]projectedKeys
	files           map[ObjectCacheKey]string
	policy          checkPolicy
	mapped          map[schema.GroupVersionKind]bool
	graph           Graph
	byIdentity      map[ObjectCacheKey]*unstructured.Unstructured
}

// NewLocalSnapshot resolves the supplied objects and generated targets without a cluster client.
func NewLocalSnapshot(ctx context.Context, base *Catalog, infos []*resource.Info, ns, policyPath string) (*Snapshot, error) {
	catalog := base.ForInput()
	c := &catalog
	s := &Snapshot{origins: make(map[ObjectCacheKey]objectOrigin), files: make(map[ObjectCacheKey]string)}
	s.mapped = make(map[schema.GroupVersionKind]bool)
	for k := range c.Resources {
		s.mapped[k] = true
	}
	var err error
	s.policy, err = readCheckPolicy(policyPath)
	if err != nil {
		return nil, err
	}
	local, mapper, err := IndexFiles(c, infos, ns)
	if err != nil {
		return nil, err
	}
	s.Reader = NewReader(nil, nil, mapper, nil, PageSize, ns)
	s.Catalog, s.Local = c, local
	s.byIdentity = make(map[ObjectCacheKey]*unstructured.Unstructured, len(infos))
	for _, info := range infos {
		obj := info.Object.(*unstructured.Unstructured)
		key := CacheKey(obj)
		s.files[key] = info.Source
		key.kind.Version = ""
		if previous := s.byIdentity[key]; previous != nil {
			return nil, fmt.Errorf("duplicate API identity %s in %s and %s", Label(obj), s.files[CacheKey(previous)], info.Source)
		}
		s.byIdentity[key] = obj
	}
	for _, f := range s.policy.Provides {
		k, err := f.GVK()
		if err != nil {
			return nil, err
		}
		namespace := f.Metadata.Namespace
		if c.ScopeForKind(k).Name() == meta.RESTScopeNameNamespace && namespace == "" {
			namespace = ns
			if namespace == "" {
				namespace = "default"
			}
		}
		if c.ScopeForKind(k).Name() == meta.RESTScopeNameRoot && namespace != "" {
			return nil, fmt.Errorf("provides: cluster-scoped %s has a namespace", k.Kind)
		}
		obj := newExpected(k, namespace, f.Metadata.Name)
		if len(validation.IsDNS1123Subdomain(obj.GetName())) != 0 {
			return nil, fmt.Errorf("provides: invalid object name %q", obj.GetName())
		}
		obj.SetLabels(f.Metadata.Labels)
		keys := make(map[string]bool)
		for _, key := range f.Keys {
			if len(validation.IsConfigMapKey(key)) != 0 {
				return nil, fmt.Errorf("provides: invalid key %q", key)
			}
			keys[key] = true
		}
		if err := s.addExpected(obj, objectOrigin{provided: true, Description: "provided by " + policyPath, keys: keys, openKeys: f.Keys == nil}); err != nil {
			return nil, err
		}
	}
	if err := s.applyProducers(ctx); err != nil {
		return nil, err
	}
	// Register projected kinds that occur only in a local mapping or fixture.
	if m, ok := s.Mapper.(*FileMapper); ok {
		for _, kind := range local.Kinds {
			if _, err := m.RESTMapping(kind.GroupKind(), kind.Version); err != nil {
				m.Add(kind, c.ScopeForKind(kind))
			}
		}
		m.Index = c.RelationIndex()
	}
	return s, nil
}

func newExpected(k schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{}}
	o.SetGroupVersionKind(k)
	o.SetName(name)
	if ns != "" {
		o.SetNamespace(ns)
	}
	return o
}

func (s *Snapshot) orderedObjects() []*unstructured.Unstructured {
	objs := slices.Collect(maps.Values(s.Local.objects))
	slices.SortFunc(objs, func(a, b *unstructured.Unstructured) int {
		return strings.Compare(a.GetAPIVersion()+"/"+Label(a), b.GetAPIVersion()+"/"+Label(b))
	})
	return objs
}

func (s *Snapshot) addExpected(obj *unstructured.Unstructured, origin objectOrigin) error {
	key := CacheKey(obj)
	logical := key
	logical.kind.Version = ""
	if prev := s.byIdentity[logical]; prev != nil {
		actual := CacheKey(prev)
		if old, ok := s.origins[actual]; ok {
			if old.mergeCreated && !origin.provided {
				// Its additive keys are recorded separately. An ordinary
				// creator supplies the same base in either traversal order.
				s.origins[actual] = origin
				return nil
			}
			if old.provided && !origin.provided {
				for k := range old.keys {
					if !origin.openKeys && !origin.keys[k] {
						return fmt.Errorf("fixture key %q conflicts with %s", k, origin.Description)
					}
				}
				declared := maps.Clone(origin.keys)
				maps.Copy(declared, old.keys)
				origin.keys = declared
				origin.openKeys = origin.openKeys && old.openKeys
				origin.Description += "; " + old.Description
				s.origins[actual] = origin
				return nil
			}
			return fmt.Errorf("conflicting declarations for %s: %s and %s", Label(obj), old.Description, origin.Description)
		}
		return nil // An input manifest supplies the authoritative fields and keys.
	}
	s.byIdentity[logical] = obj
	s.origins[key], s.Local.objects[key] = origin, obj
	if _, ok := s.Local.byKind[key.kind]; !ok {
		s.Local.Kinds = append(s.Local.Kinds, key.kind)
	}
	s.Local.byKind[key.kind] = append(s.Local.byKind[key.kind], obj)
	if _, ok := s.Catalog.RelationsByKind[key.kind]; !ok {
		s.Catalog.RelationsByKind[key.kind] = nil
	}
	return nil
}

func (p *objectProducer) mayCreate(src *unstructured.Unstructured) (bool, error) {
	if w := p.spec.When; w != nil {
		raw := FieldAt(src.Object, p.field)
		value := w.Default
		if raw != nil {
			var ok bool
			value, ok = raw.(string)
			if !ok {
				return false, fmt.Errorf("%s must be a string", w.Path)
			}
		}
		return slices.Contains(w.In, value), nil
	}
	return true, nil
}

// Every real or provided identity is a seed. A newly projected identity is
// visited once, and its ancestry bounds recursive rules that invent new names.
// Ordinary acyclic chains and the total number of input objects are unrestricted.
const (
	maxRecursiveProjections = 128
	maxRecursiveNameBytes   = 64 << 10
)

type producerTrail struct {
	previous  *producerTrail
	rule      *objectProducer
	recursive int // number of new identities from repeated rules for this seed
	nameBytes int // covers templates that repeatedly double the generated name
}

func (t *producerTrail) next(rule *objectProducer, name string) (*producerTrail, error) {
	repeated := false
	var seed *producerTrail
	for here := t; here != nil; here = here.previous {
		seed = here
		repeated = repeated || here.rule == rule
	}
	if repeated {
		seed.recursive++
		seed.nameBytes += len(name)
		if seed.recursive > maxRecursiveProjections {
			return nil, fmt.Errorf("producer cycle exceeds %d recursive projections from one input", maxRecursiveProjections)
		}
		if seed.nameBytes > maxRecursiveNameBytes {
			return nil, fmt.Errorf("producer cycle exceeds %d bytes of recursive target names from one input", maxRecursiveNameBytes)
		}
	}
	return &producerTrail{previous: t, rule: rule}, nil
}

type producerInput struct {
	object *unstructured.Unstructured
	trail  *producerTrail
}

func (s *Snapshot) applyProducers(ctx context.Context) error {
	var pending []producerInput
	for _, src := range s.orderedObjects() {
		pending = append(pending, producerInput{src, &producerTrail{}})
	}
	contributions := make(map[ObjectCacheKey]projectedKeys)
	for i := 0; i < len(pending); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		src := pending[i]
		for _, edge := range s.Catalog.RelationsByKind.ForKind(src.object.GroupVersionKind()) {
			if edge.produces == nil {
				continue
			}
			created, err := s.produce(src, edge, contributions)
			if err != nil {
				return fmt.Errorf("%s.%s: %w", Label(src.object), edge.ID, err)
			}
			pending = append(pending, created...)
		}
	}
	// A merge-only rule never supplies its target. Apply its keys after all
	// creators, so a later rule or another input can establish that identity.
	s.mergedKeys = make(map[ObjectCacheKey]projectedKeys, len(contributions))
	for key, keys := range contributions {
		target := s.byIdentity[key]
		if target == nil {
			continue
		}
		if s.immutableKeys(target) {
			continue
		}
		s.mergedKeys[CacheKey(target)] = keys
	}
	return nil
}

func (s *Snapshot) immutableKeys(obj *unstructured.Unstructured) bool {
	if s.origins[CacheKey(obj)].immutableKeys {
		return true
	}
	return obj.GetAPIVersion() == "v1" && (obj.GetKind() == "Secret" || obj.GetKind() == "ConfigMap") && obj.Object["immutable"] == true
}

func (s *Snapshot) produce(input producerInput, e *Association, contributions map[ObjectCacheKey]projectedKeys) ([]producerInput, error) {
	src, p := input.object, e.produces
	if skip, err := producerBool(p.skip, src); err != nil || skip {
		return nil, err
	}
	create, err := p.mayCreate(src)
	if err != nil {
		return nil, err
	}
	merge, err := producerBool(p.merge, src)
	if err != nil || !create && !merge {
		return nil, err
	}
	if merge && p.spec.When == nil {
		// A standalone merge rule contributes only to existing targets.
		// An explicit creation condition can also permit creation on a match.
		create = false
	}
	refs, err := e.References(src)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	raw, err := renderProducer(p.keys, src)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]bool)
	for _, key := range strings.Fields(raw) {
		if len(validation.IsConfigMapKey(key)) != 0 {
			return nil, fmt.Errorf("invalid projected key %q", key)
		}
		keys[key] = true
	}
	open, err := producerBool(p.open, src)
	if err != nil {
		return nil, err
	}
	open = open || p.keys == nil
	immutable, err := producerBool(p.immutable, src)
	if err != nil {
		return nil, err
	}
	m := &meta.RESTMapping{Scope: s.Catalog.ScopeForKind(e.To)}
	slices.SortFunc(refs, func(a, b RelationTarget) int {
		if a.Namespace != b.Namespace {
			return strings.Compare(a.Namespace, b.Namespace)
		}
		return strings.Compare(a.Name, b.Name)
	})
	var created []producerInput
	for _, ref := range refs {
		if !validReferenceSegment(ref.Name) || ref.Name == "" {
			return nil, fmt.Errorf("invalid projected name %q", ref.Name)
		}
		ns, ok := ref.targetNamespace(m, src.GetNamespace())
		if !ok {
			return nil, errors.New("invalid target namespace")
		}
		if m.Scope.Name() == meta.RESTScopeNameNamespace && len(validation.IsDNS1123Label(ns)) != 0 {
			return nil, fmt.Errorf("a namespaced %s target requires a valid namespace", e.To.Kind)
		}
		obj := newExpected(e.To, ns, ref.Name)
		identity := CacheKey(obj)
		identity.kind.Version = ""
		existing := s.byIdentity[identity]
		if existing != nil && (immutable || s.immutableKeys(existing)) {
			continue
		}
		if merge && !immutable {
			added := contributions[identity]
			if added.keys == nil {
				added.keys = make(map[string]bool)
			}
			maps.Copy(added.keys, keys)
			added.openKeys = added.openKeys || open
			contributions[identity] = added
		}
		if !create || merge && existing != nil {
			continue
		}
		if existing == nil {
			trail, err := input.trail.next(p, ref.Name)
			if err != nil {
				return nil, err
			}
			created = append(created, producerInput{obj, trail})
		}
		origin := objectOrigin{Description: "derived from " + Label(src) + " (" + e.ID + ")", keys: keys, openKeys: open, mergeCreated: merge, immutableKeys: immutable}
		if err := s.addExpected(obj, origin); err != nil {
			return nil, err
		}
	}
	return created, nil
}

// Reset drops object and property caches before observing a new live snapshot.
func (s *Snapshot) Reset() { s.Reader.Reset(); clear(s.propertyIndexes) }

func NewLiveSnapshot(reader *Reader) *Snapshot { return &Snapshot{Reader: reader} }
