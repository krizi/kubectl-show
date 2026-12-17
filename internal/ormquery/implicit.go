package ormquery

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type associationPath struct {
	source *table
	name   string
}

type mappedSQLJoin struct {
	operand, condition string
}

// The link and target form one operand, including when a LEFT JOIN filters
// the target in ON. The source key may identify a scoped arrival.
func (r *execution) mappedJoin(ctx context.Context, left, right *table, route []orm.Step, pinned schema.GroupVersionKind) (mappedSQLJoin, error) {
	key, err := r.associationLinks(ctx, left, right, route, pinned)
	if err != nil {
		return mappedSQLJoin{}, err
	}
	if err := r.materialize(ctx, right); err != nil {
		return mappedSQLJoin{}, err
	}
	alias := sqlID(right.Alias)
	return mappedSQLJoin{
		operand:   "(" + right.link + " JOIN " + right.name + " AS " + alias + " ON " + alias + "._orm_key=" + right.link + ".dst)",
		condition: right.link + ".src=" + key,
	}, nil
}

type implicitPaths struct {
	query  *execution
	tables map[string]*table
	joined map[associationPath]*table
	graph  orm.Graph
	links  []mappedSQLJoin
}

func newImplicitPaths(r *execution, tables map[string]*table, joined map[associationPath]*table) *implicitPaths {
	return &implicitPaths{query: r, tables: maps.Clone(tables), joined: maps.Clone(joined)}
}

func (p *implicitPaths) step(ctx context.Context, left *table, name string) (*table, error) {
	if p.graph == nil {
		var kinds []schema.GroupVersionKind
		for _, t := range p.tables {
			if !t.kind.Empty() {
				kinds = append(kinds, t.kind)
			}
		}
		p.graph = p.query.Graph(kinds...)
	}
	steps := p.graph.NamedSteps(left.kind, name)
	if len(steps) == 0 {
		return nil, nil // an embedded document field
	}
	if len(steps) > 1 {
		return nil, fmt.Errorf("ambiguous association %s.%s: select a target with JOIN <entity> <alias> VIA %s.%s", left.Alias, name, left.Alias, name)
	}
	match := steps[0]
	if !match.ToOne() {
		return nil, fmt.Errorf("cannot navigate to-many association %s.%s implicitly: use JOIN %s.%s with an alias", left.Alias, name, left.Alias, match.Name())
	}
	key := associationPath{left, strings.ToLower(match.Name())}
	if t := p.joined[key]; t != nil {
		return t, nil
	}
	route, err := p.graph.Expand(match)
	if err != nil {
		return nil, err
	}
	r := p.query
	right := &table{Alias: r.tableName(), kind: match.Target(), source: left, Association: match}
	link, err := r.mappedJoin(ctx, left, right, route, schema.GroupVersionKind{})
	if err != nil {
		return nil, err
	}
	r.planStep("IMPLICIT INNER JOIN %s.%s -> %s AS %s (%s, %s)", left.Alias, match.Name(), orm.KindName(right.kind), right.Alias, match.Cardinality(), match.Resolver())
	p.tables[right.Alias], p.joined[key] = right, right
	p.links = append(p.links, link)
	return right, nil
}

// Consume each qualified path once. Bind its association prefix and leave the
// final scalar, component or raw document path to the expression compiler.
func (p *implicitPaths) bind(ctx context.Context, tokens []string) ([]string, error) {
	var result []string
	for i := 0; i < len(tokens); {
		t := p.tables[strings.ToLower(unquoteID(tokens[i]))]
		j := i
		for t != nil && !t.kind.Empty() && pathContinues(tokens, j) {
			field := j + 2
			last := field
			// A catalog ID such as service-account can span tokens. If the
			// right operand starts with a bound alias, preserve subtraction.
			for last+2 < len(tokens) && tokens[last+1] == "-" && orm.IsIdentifier(tokens[last]) &&
				orm.IsIdentifier(tokens[last+2]) && p.tables[strings.ToLower(tokens[last+2])] == nil {
				last += 2
			}
			if !pathContinues(tokens, last) {
				break
			}
			name := unquoteID(strings.Join(tokens[field:last+1], ""))
			if name == "document" || slices.Contains(t.documentFields, name) || t.model != nil && t.model.Properties[name] != nil {
				break
			}
			next, err := p.step(ctx, t, name)
			if err != nil {
				return nil, err
			}
			if next == nil {
				break
			}
			t, j = next, last
		}
		end := j
		if ormWord(tokens[j]) {
			for pathContinues(tokens, end) {
				end += 2
			}
		}
		if j != i {
			result = append(result, sqlID(t.Alias))
			result = append(result, tokens[j+1:end+1]...)
		} else {
			result = append(result, tokens[i:end+1]...)
		}
		i = end + 1
	}
	return result, nil
}

func pathContinues(tokens []string, pos int) bool {
	return pos+2 < len(tokens) && tokens[pos+1] == "." && ormWord(tokens[pos+2])
}

func (r *execution) joinCondition(ctx context.Context, tokens []string, tables map[string]*table, joined map[associationPath]*table) (string, error) {
	if len(tokens) == 0 {
		return "1", nil
	}
	p := newImplicitPaths(r, tables, joined)
	bound, err := p.bind(ctx, tokens)
	if err != nil {
		return "", err
	}
	expr := ormExpression(bound, p.tables)
	if len(p.links) == 0 {
		return expr, nil
	}
	// Keep paths used only by ON in its scope so an outer join still retains
	// the left row when a target fails the predicate.
	from := p.links[0].operand
	for _, link := range p.links[1:] {
		from += " JOIN " + link.operand + " ON " + link.condition
	}
	return "EXISTS (SELECT 1 FROM " + from + " WHERE " + p.links[0].condition + " AND (" + expr + "))", nil
}
