package orm

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
)

// Relation describes one query step, including every named relation that can establish it.
type Relation struct {
	Group string
	Query string
	IDs   []string
}

// RelationPath retains the exact kinds behind the printable query, in traversal order.
type RelationPath struct {
	Query  string
	Levels []RelationLevel
}

// RelationLevel pairs the resource token shown in the query with its catalog kind.
type RelationLevel struct {
	Resource string
	Kind     schema.GroupVersionKind
}

type RelationIndex struct {
	aliases    map[string][]schema.GroupVersionKind
	labels     map[schema.GroupVersionKind]string
	discovered map[schema.GroupKind]schema.GroupVersionKind
}

var stableAPIVersion = regexp.MustCompile(`^v[0-9]+$`)

var ErrUnknownResource = errors.New("unknown resource")

func (c *Catalog) RelationIndex() *RelationIndex {
	r := &RelationIndex{
		aliases: make(map[string][]schema.GroupVersionKind), labels: make(map[schema.GroupVersionKind]string),
		discovered: c.Preferred,
	}
	kinds := make(map[schema.GroupVersionKind]bool)
	for kind, outgoing := range c.RelationsByKind {
		kinds[kind] = true
		for _, edge := range outgoing {
			if !edge.AnyTarget {
				kinds[edge.To] = true
			}
		}
	}
	for kind := range c.additionalKinds {
		kinds[kind] = true
	}
	for kind := range c.Resources {
		kinds[kind] = true
	}
	for kind := range kinds {
		plural := c.ResourceForKind(kind)
		keys := []string{VersionedName(kind.Kind, kind), VersionedName(plural.Resource, kind)}
		preferred, discovered := c.Preferred[kind.GroupKind()]
		if (!discovered && c.DefinitionOf(kind) == kind) || preferred == kind {
			keys = append(keys, ResourceViewKeys(kind, plural)...)
			keys = append(keys, c.Resources[kind].Aliases(kind)...)
		}
		for _, key := range keys {
			key = strings.ToLower(key)
			if !slices.Contains(r.aliases[key], kind) {
				r.aliases[key] = append(r.aliases[key], kind)
			}
		}
	}
	// Discovery can prefer another stable API even when only one version of
	// a type was configured locally (for example autoscaling/v1 and v2).
	nativePlurals := make(map[string]int)
	for known := range scheme.Scheme.AllKnownTypes() {
		if stableAPIVersion.MatchString(known.Version) {
			plural, _ := meta.UnsafeGuessKindToResource(known)
			nativePlurals[plural.Resource]++
		}
	}
	for kind := range kinds {
		plural := c.ResourceForKind(kind)
		// A CRD can use an arbitrary plural. Its exact Kind is a query token
		// that the live RESTMapper can resolve without guessing the API name.
		label := VersionedName(kind.Kind, kind)
		core := kind.Group == "" && kind.Version == "v1"
		unique := nativePlurals[plural.Resource] == 1
		if c.Virtual[kind] != nil && len(r.aliases[plural.Resource]) == 1 || scheme.Scheme.Recognizes(kind) && stableAPIVersion.MatchString(kind.Version) && (core || unique) {
			label = plural.Resource
		}
		r.labels[kind] = label
	}
	return r
}

func VersionedName(name string, kind schema.GroupVersionKind) string {
	name += "." + kind.Version
	if kind.Group != "" {
		name += "." + kind.Group
	}
	return name
}

func (r *RelationIndex) name(kind schema.GroupVersionKind) string { return r.labels[kind] }

func (r *RelationIndex) Resolve(arg string) (schema.GroupVersionKind, error) {
	key, object, named := strings.Cut(strings.ToLower(arg), "/")
	if key == "" || named && (object == "" || strings.Contains(object, "/")) {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid resource %q: expected a kind or kind/name", arg)
	}
	matches := r.aliases[key]
	var nativeSingular []schema.GroupVersionKind
	for _, k := range matches {
		if strings.EqualFold(r.name(k), key) {
			return k, nil
		}
		// A Kubernetes singular such as "pod" has the same precedence as its
		// canonical plural "pods" when a CRD also declares that Kind.
		if strings.EqualFold(k.Kind, key) && !strings.Contains(r.name(k), ".") {
			nativeSingular = append(nativeSingular, k)
		}
	}
	if len(nativeSingular) == 1 {
		return nativeSingular[0], nil
	}
	// An alias reported by discovery or supplied manifests takes precedence
	// over an extension that exists only in the bundled catalog.
	if len(matches) > 1 && len(r.discovered) > 0 {
		var present []schema.GroupVersionKind
		for _, kind := range matches {
			if r.discovered[kind.GroupKind()] == kind {
				present = append(present, kind)
			}
		}
		if len(present) > 0 {
			matches = present
		}
	}
	switch len(matches) {
	case 0:
		return schema.GroupVersionKind{}, fmt.Errorf("%w %q in the relations catalog", ErrUnknownResource, arg)
	case 1:
		return matches[0], nil
	}
	var options []string
	for _, k := range matches {
		options = append(options, r.name(k))
	}
	slices.Sort(options)
	return schema.GroupVersionKind{}, fmt.Errorf("ambiguous resource %q: choose %s", arg, strings.Join(options, " or "))
}

// Relations lists each declared connection once, or the immediate neighbors
// of a resource with arrows relative to that resource.
func (c *Catalog) Relations(resource string) ([]Relation, error) {
	r := c.RelationIndex()
	var focus schema.GroupVersionKind
	var endpoints []schema.GroupVersionKind
	if resource != "" {
		var err error
		focus, err = r.Resolve(resource)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, focus)
	}
	var rows []Relation
	for from, steps := range c.Graph(endpoints...) {
		if resource != "" && from != focus {
			continue
		}
		// Keep unconfigured alternate versions of one discovered resource out
		// of the overview. They still resolve when explicitly requested.
		if preferred := c.Preferred[from.GroupKind()]; resource == "" && !preferred.Empty() && preferred != from && len(c.RelationsByKind[from]) == 0 {
			continue
		}
		start := len(rows)
		var dynamic []string
		for _, step := range steps {
			if resource == "" && step.Reverse {
				continue
			}
			edges := step.Edge.Variants
			if len(edges) == 0 {
				edges = []*Association{step.Edge}
			}
			var ids []string
			for _, edge := range edges {
				if edge.AnyTarget && edge.Subresource == "" && len(edge.MatchKinds) == 0 {
					if !step.Reverse && !slices.Contains(dynamic, edge.listName()) {
						dynamic = append(dynamic, edge.listName())
					}
					continue
				}
				ids = append(ids, edge.listName())
			}
			if len(ids) == 0 {
				continue
			}
			slices.Sort(ids)
			rows = append(rows, Relation{Group: ApiGroupName(from.Group), Query: QueryRouteLabel(from, []Step{step}, r.name), IDs: ids})
		}
		// Open-ended references take their target kind from the object. Report
		// them once instead of advertising every possible CRD as a known dependency.
		if len(dynamic) > 0 || resource == "" && len(rows) == start {
			slices.Sort(dynamic)
			for i, id := range dynamic {
				dynamic[i] = SingleLine(id) + " (target from reference)"
			}
			rows = append(rows, Relation{Group: ApiGroupName(from.Group), Query: r.name(from), IDs: dynamic})
		}
	}
	slices.SortFunc(rows, func(a, b Relation) int {
		if a.Group != b.Group {
			return strings.Compare(a.Group, b.Group)
		}
		return strings.Compare(a.Query, b.Query)
	})
	return rows, nil
}

// RelationPath returns a complete shortest query expression. Each explicit
// arrow is usable as-is, including when the direction changes along the path.
func (c *Catalog) RelationPath(source, target string) (RelationPath, error) {
	r := c.RelationIndex()
	from, err := r.Resolve(source)
	if err != nil {
		return RelationPath{}, err
	}
	to, err := r.Resolve(target)
	if err != nil {
		return RelationPath{}, err
	}
	graph := c.Graph(from, to)
	steps, err := UniqueQueryRoute(from, to, "to", graph.Routes(from, to, EitherDirection), r.name)
	if err != nil {
		return RelationPath{}, err
	}
	levels := make([]RelationLevel, len(steps)+1)
	levels[0] = RelationLevel{Resource: r.name(from), Kind: from}
	for i, step := range steps {
		kind := step.Target()
		levels[i+1] = RelationLevel{Resource: r.name(kind), Kind: kind}
	}
	return RelationPath{Query: QueryRouteLabel(from, steps, r.name), Levels: levels}, nil
}
