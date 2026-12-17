package orm

import (
	"context"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Paths belong to a parent/child occurrence. One target can be reached from
// different parents, or by several independent relations from the same parent.
type RelationHop struct {
	ID, Label, Location string
	Reverse             bool
}

type relationPath []RelationHop

type RelationPaths []relationPath

type RelationNames map[QueryIdentity]RelationPaths

func (names *RelationNames) Record(key QueryIdentity, paths RelationPaths) {
	if len(paths) == 0 {
		return
	}
	if *names == nil {
		*names = make(RelationNames)
	}
	for _, path := range paths {
		known := (*names)[key]
		if !slices.ContainsFunc(known, func(p relationPath) bool { return slices.Equal(p, path) }) {
			(*names)[key] = append(known, path)
		}
	}
}

func (p RelationPaths) Then(next RelationPaths) RelationPaths {
	if len(p) == 0 {
		return next
	}
	if len(next) == 0 {
		return p
	}
	var out RelationPaths
	for _, a := range p {
		for _, b := range next {
			out = append(out, slices.Concat(a, b))
		}
	}
	return out
}

func (p RelationPaths) Reversed() RelationPaths {
	var out RelationPaths
	for _, path := range p {
		back := slices.Clone(path)
		slices.Reverse(back)
		for i := range back {
			back[i].Reverse = !back[i].Reverse
		}
		out = append(out, back)
	}
	return out
}

func (p RelationPaths) String() string {
	var paths []string
	for _, path := range p {
		var text strings.Builder
		for i, hop := range path {
			if hop.Reverse {
				if i > 0 {
					text.WriteByte(' ')
				}
				text.WriteString("← ")
			} else if i > 0 {
				text.WriteString(" → ")
			}
			text.WriteString(hop.Label)
			if hop.Location != "" {
				text.WriteString(" (" + hop.Location + ")")
			}
		}
		paths = append(paths, text.String())
	}
	return SingleLine(strings.Join(paths, " | "))
}

func (e *Association) listName() string {
	if e.Label != "" {
		return SingleLine(e.ID + " (" + e.Label + ")")
	}
	return SingleLine(e.ID)
}

func (e *Association) Hop(location string, reverse bool) RelationHop {
	label := e.Label
	if label == "" {
		label = e.ID
	}
	return RelationHop{e.ID, label, location, reverse}
}

type SelectorLink struct {
	edge           *Association
	source, target QueryIdentity
}

func (q *Reader) noteSelector(edge *Association, source, target *unstructured.Unstructured, location string) {
	key := SelectorLink{edge, IdentityOf(source), IdentityOf(target)}
	if !slices.Contains(q.SelectorLocations[key], location) {
		q.SelectorLocations[key] = append(q.SelectorLocations[key], location)
	}
}

func (q *Reader) MatchNames(step Step, from, to *unstructured.Unstructured) RelationPaths {
	if q.SelectorLocations == nil {
		return nil
	}
	if step.Reverse {
		from, to = to, from
	}
	locations := q.SelectorLocations[SelectorLink{step.Edge, IdentityOf(from), IdentityOf(to)}]
	if len(locations) == 0 {
		return RelationPaths{{step.Edge.Hop("", step.Reverse)}}
	}
	var out RelationPaths
	for _, location := range locations {
		out = append(out, relationPath{step.Edge.Hop(location, step.Reverse)})
	}
	return out
}

// Resolve each declared variant with the normal scoped lookup and its cache.
// Only variants which returned this particular object contribute a name.
func (q *Reader) RelatedWithNames(ctx context.Context, previous *unstructured.Unstructured, incoming Step, obj *unstructured.Unstructured, step Step, full bool) ([]*unstructured.Unstructured, RelationNames, error) {
	if q.SelectorLocations == nil {
		items, err := q.RelatedAfter(ctx, previous, incoming, obj, step, full)
		return items, nil, err
	}
	var matches ObjectMatches
	var names RelationNames
	for _, edge := range step.Edge.Alternatives() {
		hop := Step{Edge: edge, Reverse: step.Reverse}
		if len(edge.filePath) > 0 {
			items, paths, err := q.followFilePath(ctx, obj, hop)
			if err != nil {
				return nil, nil, err
			}
			matches.Add(items...)
			for id, via := range paths {
				names.Record(id, via)
			}
			continue
		}
		items, err := q.RelatedAfter(ctx, previous, incoming, obj, hop, full)
		if err != nil {
			return nil, nil, err
		}
		matches.Add(items...)
		for _, item := range items {
			names.Record(IdentityOf(item), q.MatchNames(hop, obj, item))
		}
	}
	return matches.Items, names, nil
}
