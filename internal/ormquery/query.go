package ormquery

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// An ON clause on a mapped association filters its targets. On a standalone
// entity or view it instead supplies the entire join condition.
func (j join) standaloneSource(tables map[string]*table) bool {
	if len(j.on) == 0 || j.via != "" {
		return false
	}
	prefix, _, dotted := strings.Cut(j.source.name, ".")
	return !dotted || tables[strings.ToLower(prefix)] == nil || strings.EqualFold(prefix, "views") || strings.EqualFold(prefix, "orm")
}

// Resolve shorthand using the mapped entity before compiling SQL. Published
// saved-view columns and explicit SELECT aliases keep their SQL names.
func (q Query) qualifySingleSource(t *table, virtual *orm.VirtualResource) Query {
	if len(q.joins) != 0 || t.kind.Empty() {
		return q
	}
	generated := virtual.GeneratedProperties()
	qualify := func(tokens []string, aliases map[string]bool) []string {
		var out []string
		for i, token := range tokens {
			name := unquoteID(token)
			isProperty := orm.IsEntityColumn(name) || generated[name] != "" || t.model != nil && t.model.Properties[name] != nil
			qualified := i > 0 && (tokens[i-1] == "." || keyword(tokens, i-1, "AS") || keyword(tokens, i-1, "COLLATE"))
			if ormWord(token) && isProperty && !qualified && !aliases[strings.ToLower(name)] &&
				!(i+1 < len(tokens) && (tokens[i+1] == "(" || tokens[i+1] == "." && strings.EqualFold(name, t.Alias))) {
				out = append(out, sqlID(t.Alias), ".")
			}
			out = append(out, token)
		}
		return out
	}
	aliases := map[string]bool{}
	if !q.defaultProjection() {
		var result []string
		for i, p := range ormProjectionParts(q.projection) {
			expr := withoutColumnAlias(p)
			if len(p) == 2 && ormWord(p[0]) && ormWord(p[1]) && !keyword(p, 0, "DISTINCT") && !keyword(p, 0, "ALL") {
				expr = p[:1]
			}
			if i > 0 {
				result = append(result, ",")
			}
			result = append(result, qualify(expr, nil)...)
			if len(expr) < len(p) {
				aliases[strings.ToLower(unquoteID(p[len(p)-1]))] = true
			}
			result = append(result, p[len(expr):]...)
		}
		q.projection = result
	}
	q.tail = qualify(q.tail, aliases)
	return q
}

type table struct {
	Alias, name    string
	kind           schema.GroupVersionKind
	objects        []*unstructured.Unstructured
	model          *orm.Entity
	documentFields []string
	Collection     *orm.Property
	source         *table
	Association    orm.Step
	containment    bool
	Property       string
	// Each mapped join has one SQL link per matching pair. A later scoped
	// association can correlate its rows with that exact link.
	link     string
	lastStep orm.Step
	arrivals [][]orm.Hop
}

func (t *table) defaultColumns() string {
	if t.Collection != nil {
		return sqlID(t.Alias) + ".value AS " + sqlID(t.Alias)
	}
	if t.kind.Empty() {
		return sqlID(t.Alias) + ".*"
	}
	return sqlID(t.Alias) + ".label AS " + sqlID(t.Alias)
}

type execution struct {
	*orm.Snapshot
	view       func(string) (string, error)
	tx         *sql.Tx
	sequence   int
	visiting   map[string]bool
	plan       *strings.Builder
	incomplete map[string]bool
}

func (r *execution) planStep(format string, args ...any) {
	if r.plan != nil {
		fmt.Fprintf(r.plan, format+"\n", args...)
	}
}

func (r *execution) tableName() string {
	r.sequence++
	return fmt.Sprintf("_orm_%d", r.sequence)
}

func (r *execution) compileView(ctx context.Context, name string, display *Hierarchy) (string, error) {
	name = strings.ToLower(name[len("views."):])
	if r.visiting[name] {
		return "", fmt.Errorf("cyclic query view %q", name)
	}
	if r.view == nil {
		return "", fmt.Errorf("unknown query view %q", name)
	}
	view, err := r.view(name)
	if err != nil {
		return "", err
	}
	r.planStep("VIEW %s", name)
	nested, err := Parse(view)
	if err != nil {
		return "", err
	}
	r.visiting[name] = true
	defer delete(r.visiting, name)
	return r.compile(ctx, nested, display)
}

func (r *execution) readSource(ctx context.Context, source source) (*table, error) {
	table := &table{Alias: source.alias}
	if strings.HasPrefix(strings.ToLower(source.name), "views.") {
		stmt, err := r.compileView(ctx, source.name, nil)
		if err != nil {
			return nil, err
		}
		table.name = "(" + stmt + ")"
		return table, nil
	}
	if strings.EqualFold(source.name, "orm.secretReferences") {
		table.name = r.tableName()
		return table, r.secretReferenceTable(ctx, table.name)
	}
	if strings.EqualFold(source.name, "orm.events") {
		table.kind = orm.EventKind
		// The normalized event source exposes the recorded object references
		// even after their Kubernetes targets have been deleted.
		table.documentFields = []string{"regarding", "related"}
		var err error
		table.objects, err = r.Events(ctx)
		if err != nil {
			return nil, err
		}
		return table, r.materialize(ctx, table)
	}
	kind, err := r.EntityKind(source.name)
	if err != nil {
		return nil, err
	}
	table.kind = kind
	if strings.Contains(source.name, "/") {
		table.objects, err = r.ObjectsExact(ctx, kind)
	} else {
		table.objects, err = r.Objects(ctx, kind)
	}
	if err != nil {
		return nil, err
	}
	return table, r.materialize(ctx, table)
}

func (r *execution) compile(ctx context.Context, q Query, display *Hierarchy) (string, error) {
	// A bare view is displayed like its defining query. As a relational
	// subquery its public columns are the only columns visible to callers.
	if q.bareView() {
		return r.compileView(ctx, q.root.name, display)
	}
	root, err := r.readSource(ctx, q.root)
	if err != nil {
		return "", err
	}
	if r.plan != nil {
		r.planStep("FROM %s AS %s", q.root.name, root.Alias)
		if v := r.Catalog.Virtual[root.kind]; v != nil {
			r.planStep("  virtual %s from %s", orm.KindName(root.kind), orm.KindName(v.Parent))
			for _, edge := range r.TemplateSources(root.kind) {
				r.planStep("  template %s.%s", r.Catalog.EntityName(edge.From), orm.AssociationName(edge.ID))
			}
		}
	}
	q = q.qualifySingleSource(root, r.Catalog.Virtual[root.kind])
	tables := map[string]*table{strings.ToLower(root.Alias): root}
	from := root.name + " AS " + sqlID(root.Alias)
	sources := []*table{root}
	joined := map[associationPath]*table{}
	for _, j := range q.joins {
		if _, ok := tables[strings.ToLower(j.source.alias)]; ok {
			return "", fmt.Errorf("duplicate alias %q", j.source.alias)
		}
		joinKind := "INNER JOIN"
		join := " JOIN "
		if j.left {
			join = " LEFT JOIN "
			joinKind = "LEFT JOIN"
		}
		if values := collectionSource(j.source, tables); values != nil {
			if j.via != "" {
				return "", fmt.Errorf("VIA requires an entity association")
			}
			r.planStep("%s %s AS %s (collection)", joinKind, j.source.name, values.Alias)
			tables[strings.ToLower(values.Alias)] = values
			condition, err := r.joinCondition(ctx, j.on, tables, joined)
			if err != nil {
				return "", err
			}
			from += join + values.name + " AS " + sqlID(values.Alias) + " ON " + condition
			sources = append(sources, values)
			continue
		}
		if j.standaloneSource(tables) {
			right, err := r.readSource(ctx, j.source)
			if err != nil {
				return "", err
			}
			r.planStep("%s %s AS %s ON %s", joinKind, j.source.name, right.Alias, formatORMTokens(j.on))
			tables[strings.ToLower(right.Alias)] = right
			condition, err := r.joinCondition(ctx, j.on, tables, joined)
			if err != nil {
				return "", err
			}
			from += join + right.name + " AS " + sqlID(right.Alias) + " ON " + condition
			sources = append(sources, right)
			continue
		}
		choice, route, err := joinRoute(r.Snapshot, tables, j.source.name, j.via)
		if err != nil {
			return "", err
		}
		left := choice.table
		right := &table{Alias: j.source.alias, kind: route[len(route)-1].Target(), source: left, Association: choice.step, containment: ownershipPath(route)}
		if r.plan != nil {
			r.planStep("%s %s.%s -> %s AS %s (%s, %s)", joinKind, left.Alias, choice.step.Name(), orm.KindName(right.kind), right.Alias, choice.step.Cardinality(), choice.step.Resolver())
			if len(j.on) != 0 {
				r.planStep("  ON %s", formatORMTokens(j.on))
			}
			if choice.step.Edge.Via == "relationPath" {
				var steps []string
				for _, step := range route {
					steps = append(steps, step.Name())
				}
				r.planStep("  path %s", strings.Join(steps, " -> "))
			}
		}
		var pinned schema.GroupVersionKind
		if strings.Contains(j.source.name, "/") {
			pinned = right.kind
		}
		link, err := r.mappedJoin(ctx, left, right, route, pinned)
		if err != nil {
			return "", err
		}
		tables[strings.ToLower(right.Alias)] = right
		from += join + link.operand + " ON " + link.condition
		if len(j.on) != 0 {
			condition, err := r.joinCondition(ctx, j.on, tables, joined)
			if err != nil {
				return "", err
			}
			from += " AND (" + condition + ")"
		} else if !j.left && pinned.Empty() && choice.step.ToOne() {
			joined[associationPath{left, strings.ToLower(choice.step.Name())}] = right
		}
		sources = append(sources, right)
	}
	paths := newImplicitPaths(r, tables, joined)
	projected, err := paths.bind(ctx, q.projection)
	if err != nil {
		return "", err
	}
	tail, err := paths.bind(ctx, q.tail)
	if err != nil {
		return "", err
	}
	for _, link := range paths.links {
		from += " JOIN " + link.operand + " ON " + link.condition
	}
	var projection string
	if q.defaultProjection() {
		var cols []string
		for _, s := range sources {
			cols = append(cols, s.defaultColumns())
		}
		projection = strings.Join(cols, ", ")
	} else {
		projection = ormProjection(projected, paths.tables)
	}
	if r.plan != nil {
		if !q.defaultProjection() {
			r.planStep("  SELECT %s", formatORMTokens(q.projection))
		}
		if len(q.tail) > 0 {
			r.planStep("  %s", formatORMTokens(q.tail))
		}
	}
	body := " FROM " + from + " " + ormExpression(tail, paths.tables)
	stmt := "SELECT " + projection + body
	if display != nil {
		extra, err := display.plan(ctx, r, q, sources)
		if err != nil {
			return "", err
		}
		if extra != "" {
			// Check the original column namespace and ORDER BY ordinals before
			// appending private keys to the presentation query.
			prepared, err := r.tx.PrepareContext(ctx, stmt)
			if err != nil {
				return "", err
			}
			if err := prepared.Close(); err != nil {
				return "", err
			}
			stmt = "SELECT " + projection + ", " + extra + body
		}
	}
	return stmt, nil
}

func (r *execution) associationLinks(ctx context.Context, left, right *table, route []orm.Step, pinned schema.GroupVersionKind) (string, error) {
	right.link, right.lastStep = r.tableName(), route[len(route)-1]
	if _, err := r.tx.ExecContext(ctx, "CREATE TABLE "+right.link+"(src NOT NULL,dst TEXT NOT NULL, PRIMARY KEY(src,dst))"); err != nil {
		return "", err
	}
	insert, err := r.tx.PrepareContext(ctx, "INSERT INTO "+right.link+"(rowid,src,dst) VALUES (?,?,?)")
	if err != nil {
		return "", err
	}
	defer insert.Close()
	seen := make(map[string]bool)
	add := func(source any, hops []orm.Hop) error {
		found, err := r.WalkAssociation(ctx, hops, left.lastStep, route, pinned, true)
		if err != nil {
			return err
		}
		// Several hidden paths can reach the same terminal object. They share
		// one SQL row but each arrival remains available for the next hop.
		links := make(map[string]int)
		for _, hop := range found {
			key := orm.ObjectKey(hop.Object)
			i, ok := links[key]
			if !ok {
				i = len(right.arrivals)
				if _, err := insert.ExecContext(ctx, i+1, source, key); err != nil {
					return err
				}
				links[key] = i
				right.arrivals = append(right.arrivals, nil)
				if !seen[key] {
					seen[key] = true
					right.objects = append(right.objects, hop.Object)
				}
			}
			right.arrivals[i] = append(right.arrivals[i], hop)
		}
		return nil
	}
	if orm.ScopedTransition(left.lastStep, route[0]) {
		for i, arrivals := range left.arrivals {
			if err := add(i+1, arrivals); err != nil {
				return "", err
			}
		}
		return left.link + ".rowid", nil
	}
	for _, obj := range left.objects {
		if err := add(orm.ObjectKey(obj), []orm.Hop{{Object: obj}}); err != nil {
			return "", err
		}
	}
	return sqlID(left.Alias) + "._orm_key", nil
}

func (r *execution) materialize(ctx context.Context, t *table) error {
	t.name = r.tableName()
	t.model = r.Catalog.Model(t.kind)
	if _, err := r.tx.ExecContext(ctx, "CREATE TABLE "+t.name+"(_orm_key TEXT PRIMARY KEY,label TEXT,name TEXT,namespace TEXT,kind TEXT,apiVersion TEXT,origin TEXT,document TEXT,parentKind TEXT,parentName TEXT,id,parentId TEXT,_orm_properties TEXT)"); err != nil {
		return err
	}
	stmt, err := r.tx.PrepareContext(ctx, "INSERT INTO "+t.name+" VALUES(?,?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	seen := map[string]string{}
	for _, o := range t.objects {
		rec, err := r.Record(o)
		if err != nil {
			return fmt.Errorf("%s: %w", orm.Label(o), err)
		}
		if prev, exists := seen[rec.Key]; exists {
			return fmt.Errorf("duplicate entity id for %s and %s", prev, orm.Label(o))
		}
		seen[rec.Key] = orm.Label(o)
		properties, err := json.Marshal(rec.Properties)
		if err != nil {
			return err
		}
		body, err := json.Marshal(o.Object)
		if err != nil {
			return err
		}
		origin, parent := r.SourceOf(o)
		var parentKind, parentName any
		if parent != nil {
			parentKind, parentName = parent.Kind, parent.Name
		}
		if _, err = stmt.ExecContext(ctx, orm.ObjectKey(o), orm.Label(o), o.GetName(), o.GetNamespace(), o.GetKind(), o.GetAPIVersion(), origin, string(body), parentKind, parentName, rec.ID, rec.Parent, string(properties)); err != nil {
			return err
		}
	}
	return nil
}

func ormProjectionParts(tokens []string) [][]string {
	var parts [][]string
	start, depth := 0, 0
	for i, t := range tokens {
		switch t {
		case "(":
			depth++
		case ")":
			depth--
		case ",":
			if depth == 0 {
				parts = append(parts, tokens[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, tokens[start:])
}

func ormProjection(tokens []string, tables map[string]*table) string {
	prefix := ""
	if keyword(tokens, 0, "DISTINCT") || keyword(tokens, 0, "ALL") {
		prefix = tokens[0] + " "
		tokens = tokens[1:]
	}
	var columns []string
	for _, p := range ormProjectionParts(tokens) {
		expr := ormExpression(p, tables)
		if len(p) >= 3 && ormWord(p[0]) && p[1] == "." {
			simple := true
			for j := 2; j < len(p); j++ {
				if j%2 == 0 && !ormWord(p[j]) || j%2 != 0 && p[j] != "." {
					simple = false
					break
				}
			}
			if simple {
				expr += " AS " + sqlID(unquoteID(p[len(p)-1]))
			}
		}
		columns = append(columns, expr)
	}
	return prefix + strings.Join(columns, ", ")
}

func jsonFieldPath(path []string) string {
	p := "$"
	for _, field := range path {
		p += "." + strconv.Quote(field)
	}
	return sqlString(p)
}

// SQLite expands one array element or map entry per row and retains indexes
// and keys. LEFT JOIN then supplies the same empty-collection behavior as an
// outer join between two entities.
func collectionSource(source source, tables map[string]*table) *table {
	fields := strings.Split(source.name, ".")
	if len(fields) < 2 {
		return nil
	}
	t := tables[strings.ToLower(fields[0])]
	if t == nil {
		return nil
	}
	path := fields[1:]
	var p *orm.Property
	column := sqlID(t.Alias) + "._orm_properties"
	if t.model != nil {
		p = &orm.Property{Members: t.model.Properties}
	} else if t.Collection != nil {
		p = t.Collection.Element
		column = sqlID(t.Alias) + ".value"
		if path[0] == "value" {
			path = path[1:]
		}
	}
	for _, name := range path {
		if p == nil {
			return nil
		}
		p = p.Members[name]
	}
	if p == nil || (p.Kind != "list" && p.Kind != "map") {
		return nil
	}
	return &table{Alias: source.alias, Collection: p, source: t, Property: strings.Join(fields[1:], "."), name: "json_each(json_extract(" + column + "," + jsonFieldPath(path) + "))"}
}

func ormExpression(parts []string, tables map[string]*table) string {
	var out []string
	for i := 0; i < len(parts); i++ {
		t := tables[strings.ToLower(unquoteID(parts[i]))]
		if t == nil || (t.kind.Empty() && t.Collection == nil) || i+2 >= len(parts) || parts[i+1] != "." || !ormWord(parts[i+2]) {
			out = append(out, parts[i])
			continue
		}
		var path []string
		for i+2 < len(parts) && parts[i+1] == "." && ormWord(parts[i+2]) {
			path = append(path, unquoteID(parts[i+2]))
			i += 2
		}
		alias := sqlID(t.Alias) + "."
		if t.Collection != nil {
			if path[0] == "key" || path[0] == "value" {
				if len(path) == 1 {
					out = append(out, alias+sqlID(path[0]))
					continue
				}
				if path[0] == "value" {
					path = path[1:]
				}
			}
			out = append(out, "json_extract("+alias+"value,"+jsonFieldPath(path)+")")
			continue
		}
		if len(path) == 1 && orm.IsEntityColumn(path[0]) {
			out = append(out, alias+sqlID(path[0]))
			continue
		}
		column := "document"
		if path[0] == "document" {
			path = path[1:]
		} else if t.model != nil && t.model.Properties[path[0]] != nil {
			column = "_orm_properties"
		}
		out = append(out, "json_extract("+alias+column+","+jsonFieldPath(path)+")")
	}
	return strings.Join(out, " ")
}
