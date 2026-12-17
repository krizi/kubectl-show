package ormquery

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	sqlite3 "github.com/ncruces/go-sqlite3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Alias relationships come from the query planner. The display consumes only
// rows that survive the SQL joins, filters, ordering and limit.
type Hierarchy struct {
	compact bool
	Levels  []Level
	Order   []int // display parent before children
	Columns []Column
	Owners  map[string][]Owner // backing objects of virtual entities displayed as roots
}

type Level struct {
	Alias, CollectionType, Property string
	ToOne                           bool
	Source, Parent                  int    // SQL join source and oriented display parent
	Qualify                         bool   // distinguish two roles of the same kind
	Relation                        string // label for distinct associations to the same kind
	EmptyRole                       string
	AbsentTargets                   map[string]string
}

type Column struct {
	Level   int
	OnOwner bool
}

type Owner struct{ Key, Label string }

func ownershipPath(route []orm.Step) bool {
	for _, s := range route {
		if s.Reverse != route[0].Reverse || (s.Edge.Children == nil && s.Edge.TemplateScope == nil && s.Edge.Via != "controllerOwner") {
			return false
		}
	}
	return len(route) > 0
}

// Prefer the one side. Ownership takes precedence if one object has several
// independent parents, such as a Pod with both a Deployment and a Node.
func (t *table) parentDirection() (sourceIsParent bool, priority int) {
	if t.Collection != nil {
		return true, 2
	}
	step := t.Association
	priority = 1
	if t.containment {
		priority = 2
	}
	switch step.Edge.Cardinality {
	case "one-to-many":
		return !step.Reverse, priority
	case "many-to-one":
		return step.Reverse, priority
	default:
		if t.containment {
			return !step.Reverse, priority
		}
		return false, 0
	}
}

// Distinct associations from one alias to the same kind are separate branches
// of that source, even when one of them would normally put its target first.
func namedRelationBranches(tables []*table) map[*table]string {
	type target struct {
		source *table
		kind   schema.GroupVersionKind
	}
	siblings := make(map[target][]*table)
	for _, t := range tables {
		if t.Association.Edge != nil {
			key := target{t.source, t.kind}
			siblings[key] = append(siblings[key], t)
		}
	}
	branches := make(map[*table]string)
	for _, group := range siblings {
		if len(group) < 2 {
			continue
		}
		names := make(map[string]int)
		for _, t := range group {
			names[t.Association.Name()]++
		}
		if len(names) < 2 {
			continue
		}
		for _, t := range group {
			name := t.Association.Name()
			if names[name] > 1 {
				name += " [" + t.Alias + "]"
			}
			branches[t] = name
		}
	}
	return branches
}

func (h *Hierarchy) plan(ctx context.Context, r *execution, q Query, tables []*table) (string, error) {
	if tables[0].kind.Empty() || (len(tables) == 1 && r.Catalog.Virtual[tables[0].kind] == nil) {
		return "", nil
	}
	for i, t := range q.tail {
		if (strings.EqualFold(t, "GROUP") && keyword(q.tail, i+1, "BY")) || strings.EqualFold(t, "HAVING") && (i == 0 || q.tail[i-1] != ".") {
			return "", nil
		}
	}
	if keyword(q.projection, 0, "DISTINCT") {
		return "", nil
	}

	levels := make([]Level, len(tables))
	index := map[*table]int{}
	aliases := map[string]int{}
	parents := make([]int, len(tables))
	priority := make([]int, len(tables))
	neighbors := make([][]int, len(tables))
	counts := map[schema.GroupVersionKind]int{}
	hasHierarchy := false
	branches := namedRelationBranches(tables)
	for i, t := range tables {
		index[t], aliases[strings.ToLower(t.Alias)] = i, i
		counts[t.kind]++
		levels[i] = Level{Alias: t.Alias, Source: -1, Parent: -1, Relation: branches[t]}
		if t.Collection != nil {
			levels[i].CollectionType = t.Collection.Kind
			levels[i].Property = t.Property
		}
		if t.Association.Edge != nil {
			levels[i].ToOne = t.Association.ToOne()
		}
		if i == 0 {
			continue
		}
		// A general SQL ON condition has no mapped direction.
		if t.source == nil {
			return "", nil
		}
		source := index[t.source]
		levels[i].Source = source
		neighbors[source] = append(neighbors[source], i)
		neighbors[i] = append(neighbors[i], source)
		sourceIsParent, rank := t.parentDirection()
		if levels[i].Relation != "" {
			sourceIsParent, rank = true, 1
		}
		if rank == 0 {
			continue
		}
		hasHierarchy = true
		parent, child := i, source
		if sourceIsParent {
			parent, child = source, i
		}
		if rank > priority[child] {
			parents[child], priority[child] = parent, rank
		}
	}
	root := 0
	for priority[root] > 0 {
		root = parents[root]
	}
	virtualRoot := r.Catalog.Virtual[tables[root].kind] != nil
	if !hasHierarchy && !virtualRoot {
		return "", nil
	}
	var order []int
	var visit func(int, int)
	visit = func(i, parent int) {
		levels[i].Parent = parent
		levels[i].Qualify = counts[tables[i].kind] > 1 && tables[i].Collection == nil && levels[i].Relation == ""
		order = append(order, i)
		for _, child := range neighbors[i] {
			if child != parent {
				visit(child, i)
			}
		}
	}
	visit(root, -1)

	// Two independent collections can be drawn as siblings when the SQL
	// matches form their product. A cross-branch predicate or a row limit
	// can select individual pairs and must keep those pairings visible.
	var predicates [][]string
	childCounts := make([]int, len(levels))
	for _, level := range levels {
		if level.Parent >= 0 {
			childCounts[level.Parent]++
		}
	}
	if slices.ContainsFunc(childCounts, func(n int) bool { return n > 1 }) {
		for i, t := range q.tail {
			if i > 0 && q.tail[i-1] == "." {
				continue
			}
			if strings.EqualFold(t, "LIMIT") || strings.EqualFold(t, "OFFSET") {
				return "", nil
			}
		}
		if keyword(q.tail, 0, "WHERE") {
			end := len(q.tail)
			for i := 1; i < len(q.tail); i++ {
				if keyword(q.tail, i, "ORDER") && keyword(q.tail, i+1, "BY") {
					end = i
					break
				}
			}
			predicates = append(predicates, q.tail[1:end])
		}
		for _, join := range q.joins {
			if len(join.on) > 0 {
				// An outer collection can be absent depending on another alias,
				// even if the predicate does not mention the new collection.
				predicate := append([]string{sqlID(join.source.alias), ".", "key", "AND"}, join.on...)
				predicates = append(predicates, predicate)
			}
		}
	}
	expressions := append(slices.Clone(predicates), q.projection)
	functions, err := scalarProjectionFunctions(ctx, r.tx, expressions)
	if err != nil {
		return "", err
	}
	for _, pred := range predicates {
		if _, ok := projectionLevel(pred, aliases, levels, order, functions); !ok {
			return "", nil
		}
	}
	var columns []Column
	if !q.defaultProjection() {
		for _, part := range ormProjectionParts(q.projection) {
			if len(part) == 1 && part[0] == "*" {
				return "", nil
			}
			col, ok := projectionLevel(withoutColumnAlias(part), aliases, levels, order, functions)
			if !ok {
				return "", nil
			}
			col.OnOwner = col.OnOwner && r.Catalog.Virtual[tables[col.Level].kind] != nil
			columns = append(columns, col)
		}
	}
	h.Levels, h.Order, h.Columns = levels, order, columns
	if h.compact && r.plan == nil {
		for i := 1; i < len(levels); i++ {
			if len(q.joins[i-1].on) == 0 {
				if err := levels[i].placementHints(ctx, r, tables[i]); err != nil {
					return "", err
				}
			}
		}
	}
	for _, t := range tables {
		if r.Catalog.Virtual[t.kind] == nil {
			continue
		}
		if h.Owners == nil {
			h.Owners = make(map[string][]Owner)
		}
		for _, o := range t.objects {
			id := orm.ObjectKey(o)
			if _, ok := h.Owners[id]; ok {
				continue
			}
			var path []Owner
			for row := r.VirtualRows[o]; row != nil; row = r.VirtualRows[row.Parent] {
				path = append(path, Owner{orm.ObjectKey(row.Parent), orm.Label(row.Parent)})
			}
			slices.Reverse(path)
			h.Owners[id] = path
		}
	}
	var extra []string
	for i, t := range tables {
		key, label := "_orm_key", "label"
		if t.Collection != nil {
			key, label = "key", "value"
		}
		for j, col := range []string{key, label} {
			extra = append(extra, fmt.Sprintf("%s.%s AS _orm_tree_%d_%d", sqlID(t.Alias), col, i, j))
		}
	}
	return strings.Join(extra, ", "), nil
}

// A Pod carries the assigned Node name even in a partial manifest set. For
// candidateNodes, reuse the Node list already read by the affinity join.
func (l *Level) placementHints(ctx context.Context, r *execution, t *table) error {
	if l.Relation == "" || t.Association.Reverse || t.source == nil ||
		t.source.kind != (schema.GroupVersionKind{Version: "v1", Kind: "Pod"}) ||
		t.kind != (schema.GroupVersionKind{Version: "v1", Kind: "Node"}) || len(t.source.objects) == 0 {
		return nil
	}
	edge := t.Association.Edge
	if edge.Via == "nodeAffinity" {
		nodes, err := r.Selected(ctx, t.kind, r.Namespace, true, metav1.ListOptions{Limit: r.ChunkSize})
		if err != nil {
			return err
		}
		l.EmptyRole = fmt.Sprintf("0 of %d Nodes match", len(nodes))
		if len(nodes) == 0 {
			l.EmptyRole = "no Nodes in scope"
			if r.Local != nil {
				l.EmptyRole = "no Nodes supplied"
			}
		}
	} else if edge.Via == "nameRef" && t.Association.Name() == "node" {
		l.EmptyRole = "unassigned"
		l.AbsentTargets = make(map[string]string)
		suffix := " (Node absent from input)"
		if r.Local == nil {
			suffix = " (Node not found)"
		}
		for _, pod := range t.source.objects {
			refs, err := edge.References(pod)
			if err != nil {
				return err
			}
			if len(refs) == 1 {
				l.AbsentTargets[orm.ObjectKey(pod)] = refs[0].Name + suffix
			}
		}
	}
	return nil
}

// SQLite's function registry also covers extension functions. Only deterministic
// scalar expressions can share a cell across several matching join rows.
type sqlFunction struct {
	name  string
	arity int
}

func scalarProjectionFunctions(ctx context.Context, tx *sql.Tx, expressions [][]string) (map[sqlFunction]bool, error) {
	called := slices.ContainsFunc(expressions, func(tokens []string) bool {
		for i := 1; i < len(tokens); i++ {
			if tokens[i] == "(" && ormWord(tokens[i-1]) {
				return true
			}
		}
		return false
	})
	if !called {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT lower(name), narg, type = 's' AND (flags & ?) <> 0 FROM pragma_function_list", int(sqlite3.DETERMINISTIC))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	functions := map[sqlFunction]bool{}
	for rows.Next() {
		var f sqlFunction
		var scalar bool
		if err := rows.Scan(&f.name, &f.arity, &scalar); err != nil {
			return nil, err
		}
		functions[f] = scalar
	}
	return functions, rows.Err()
}

func scalarCall(name string, args []string, functions map[sqlFunction]bool) bool {
	arity, depth := 0, 0
	for i, t := range args {
		if depth == 0 {
			if t == ")" {
				if allowed, ok := functions[sqlFunction{name, arity}]; ok {
					return allowed
				}
				// SQLite encodes minimum arities as -2-minArgs and accepts
				// any arity for a variadic function registered with -1.
				for minArgs := arity; minArgs >= 0; minArgs-- {
					if allowed, ok := functions[sqlFunction{name, -2 - minArgs}]; ok {
						return allowed
					}
				}
				return functions[sqlFunction{name, -1}]
			}
			if i == 0 || t == "," {
				arity++
			}
		}
		switch t {
		case "(":
			depth++
		case ")":
			depth--
		}
	}
	return false
}

func withoutColumnAlias(p []string) []string {
	n := len(p)
	if n < 2 || !ormWord(p[n-1]) {
		return p
	}
	last := p[n-2]
	if strings.EqualFold(last, "AS") {
		return p[:n-2]
	}
	if last == ")" || strings.EqualFold(last, "END") || strings.HasPrefix(last, "'") || last[0] >= '0' && last[0] <= '9' || n >= 3 && p[n-3] == "." && ormWord(last) {
		return p[:n-1]
	}
	return p
}

// Place a projection on the deepest alias supplying its value. A scalar that
// combines independent sibling branches belongs to the relational result row.
func projectionLevel(part []string, aliases map[string]int, levels []Level, order []int, functions map[sqlFunction]bool) (Column, bool) {
	used := map[int]bool{}
	for i := 0; i < len(part); i++ {
		t := part[i]
		if !ormWord(t) {
			continue
		}
		name := strings.ToLower(unquoteID(t))
		if level, ok := aliases[name]; ok && i+2 < len(part) && part[i+1] == "." && ormWord(part[i+2]) {
			used[level] = true
			for i+2 < len(part) && part[i+1] == "." && ormWord(part[i+2]) {
				i += 2
			}
			continue
		}
		if i+1 < len(part) && part[i+1] == "(" && (name == "cast" || scalarCall(name, part[i+2:], functions)) {
			continue
		}
		switch strings.ToUpper(t) {
		case "CASE", "WHEN", "THEN", "ELSE", "END", "IS", "NOT", "NULL", "TRUE", "FALSE", "AND", "OR", "LIKE", "GLOB", "IN", "BETWEEN", "ESCAPE", "AS", "INTEGER", "REAL", "TEXT", "NUMERIC", "BLOB":
		default:
			return Column{}, false
		}
	}
	col := Column{Level: order[0]}
	for _, i := range order {
		if used[i] {
			col.Level = i
		}
	}
	for i := col.Level; i >= 0; i = levels[i].Parent {
		delete(used, i)
	}
	col.OnOwner = len(part) == 3 && slices.Contains([]string{"parentKind", "parentName", "parentId"}, unquoteID(part[2]))
	return col, len(used) == 0
}
