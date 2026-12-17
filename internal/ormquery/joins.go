package ormquery

import (
	"fmt"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type joinChoice struct {
	table *table
	step  orm.Step
}

func joinRoute(s *orm.Snapshot, tables map[string]*table, name, via string) (joinChoice, []orm.Step, error) {
	var candidates []joinChoice
	selector := name
	if via != "" {
		selector = via
	}
	prefix, property, named := strings.Cut(selector, ".")
	left := tables[strings.ToLower(prefix)]
	named = named && left != nil
	var target schema.GroupVersionKind
	var err error
	if via != "" && !named {
		return joinChoice{}, nil, fmt.Errorf("unknown source alias in VIA %s", via)
	}
	if !named || via != "" {
		target, err = s.EntityKind(name)
		if err != nil {
			return joinChoice{}, nil, err
		}
	}
	var kinds []schema.GroupVersionKind
	if !target.Empty() {
		kinds = append(kinds, target)
	}
	for _, table := range tables {
		if !table.kind.Empty() {
			kinds = append(kinds, table.kind)
		}
	}
	graph := s.Graph(kinds...)
	for _, table := range tables {
		if table.kind.Empty() || named && table != left {
			continue
		}
		for _, neighbor := range graph[table.kind] {
			for _, edge := range neighbor.Edge.Alternatives() {
				step := orm.Step{Edge: edge, Reverse: neighbor.Reverse}
				if !target.Empty() && step.Target() != target {
					continue
				}
				if named && step.MatchesName(property) || !named && !edge.AnyTarget {
					candidates = append(candidates, joinChoice{table, step})
				}
			}
		}
	}
	if len(candidates) != 1 {
		var names []string
		for _, c := range candidates {
			names = append(names, c.table.Alias+"."+c.step.Name())
		}
		slices.Sort(names)
		if len(names) == 0 {
			return joinChoice{}, nil, fmt.Errorf("no mapped association to %q", name)
		}
		return joinChoice{}, nil, fmt.Errorf("ambiguous JOIN %s (%s)", name, strings.Join(slices.Compact(names), ", "))
	}
	c := candidates[0]
	route, err := graph.Expand(c.step)
	return c, route, err
}
