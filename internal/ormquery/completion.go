package ormquery

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/krizi/kubectl-orm/internal/orm"
)

// These are the characters that can occur in mapped names and qualified GVKs.
// Qualified names are inserted as quoted ORM identifiers.
var shellNameChars = regexp.MustCompile(`^[A-Za-z0-9_./-]*`)

var shellBareName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:-[A-Za-z_][A-Za-z0-9_]*)*$`)

func shellQueryPrefix(before string) string {
	expr := strings.TrimLeftFunc(before, unicode.IsSpace)
	if i := strings.IndexFunc(expr, unicode.IsSpace); i >= 0 &&
		(strings.EqualFold(expr[:i], "query") || strings.EqualFold(expr[:i], "explain")) {
		expr = strings.TrimLeftFunc(expr[i:], unicode.IsSpace)
		if len(expr) > 0 && (expr[0] == '"' || expr[0] == '\'') {
			expr = expr[1:]
		}
	}
	return expr
}

// Parse up to the unfinished source using the query grammar. In particular,
// keywords inside string literals and quoted identifiers never open a slot.
func shellSourceAt(expr string) (q Query, slot int, ok bool) {
	for i := 0; i < len(expr); {
		token := ormToken.FindString(expr[i:])
		if token == "" {
			break
		}
		i += len(token)
		if strings.EqualFold(token, "FROM") || strings.EqualFold(token, "JOIN") {
			slot = i
		}
	}
	if slot == 0 {
		return q, 0, false
	}
	q, err := Parse(expr[:slot] + " Completion")
	return q, slot, err == nil
}

// Bind aliases preceding the incomplete JOIN with the same association routes
// as query execution. This includes aliases introduced by a previous named JOIN.
func (s *Engine) shellJoinSource(q Query, alias string) *table {
	tables := make(map[string]*table)
	bind := func(src source) *table {
		t := &table{Alias: src.alias}
		if kind, err := s.Snapshot.EntityKind(src.name); err == nil {
			t.kind = kind
		} else if strings.EqualFold(src.name, "orm.events") {
			t.kind = orm.EventKind
		}
		t.model = s.Snapshot.Catalog.Model(t.kind)
		return t
	}
	tables[strings.ToLower(q.root.alias)] = bind(q.root)
	for _, j := range q.joins[:len(q.joins)-1] {
		source := collectionSource(j.source, tables)
		if source == nil {
			if j.standaloneSource(tables) {
				source = bind(j.source)
			} else {
				_, route, err := joinRoute(s.Snapshot, tables, j.source.name, j.via)
				if err != nil {
					return nil
				}
				kind := route[len(route)-1].Target()
				source = &table{Alias: j.source.alias, kind: kind, model: s.Snapshot.Catalog.Model(kind)}
			}
		}
		tables[strings.ToLower(j.source.alias)] = source
	}
	return tables[strings.ToLower(alias)]
}

// pos is the byte offset used by x/term. Complete only the current identifier,
// keeping the rest of the line, including any following alias or predicate.
func (s *Engine) Complete(line string, pos int) (string, int, []string) {
	expr := shellQueryPrefix(line[:pos])
	q, slot, ok := shellSourceAt(expr)
	if !ok {
		return line, pos, nil
	}
	part := strings.TrimLeftFunc(expr[slot:], unicode.IsSpace)
	var relationSource *table
	if len(q.joins) > 0 {
		token := ormToken.FindString(part)
		rest := strings.TrimLeftFunc(part[len(token):], unicode.IsSpace)
		if ormWord(token) && strings.HasPrefix(rest, ".") {
			relationSource = s.shellJoinSource(q, unquoteID(token))
			if relationSource != nil {
				part = strings.TrimLeftFunc(rest[1:], unicode.IsSpace)
			}
		}
	}
	prefix := part
	quoted := strings.HasPrefix(part, `"`)
	if quoted {
		prefix = strings.TrimSuffix(part[1:], `"`)
	}
	if shellNameChars.FindString(prefix) != prefix {
		return line, pos, nil
	}
	filter := strings.ToLower(prefix)
	var matches []string
	add := func(name, catalogID string) {
		lower := strings.ToLower(name)
		short := lower[strings.LastIndexByte(lower, '/')+1:]
		if !strings.HasPrefix(lower, filter) && !strings.HasPrefix(short, filter) && !strings.HasPrefix(strings.ToLower(catalogID), filter) {
			return
		}
		if quoted || !shellBareName.MatchString(name) || Clause(name) {
			name = sqlID(name)
		}
		matches = append(matches, name)
	}
	if relationSource == nil {
		for _, entity := range s.Snapshot.EntityTypes() {
			add(entity.Name, "")
		}
	} else if !relationSource.kind.Empty() {
		for _, step := range s.Snapshot.NamedRelations(relationSource.kind) {
			add(step.Name(), step.CatalogName())
		}
	}
	slices.Sort(matches)
	matches = slices.Compact(matches)
	if len(matches) == 0 {
		return line, pos, nil
	}
	if slot == len(expr) {
		if !strings.HasPrefix(line[pos:], " ") {
			line = line[:pos] + " " + line[pos:]
		}
		pos++
	}
	if len(matches) > 1 {
		return line, pos, matches
	}
	start := pos - len(part)
	end := pos + len(shellNameChars.FindString(line[pos:]))
	if quoted && !strings.HasSuffix(part[1:], `"`) && strings.HasPrefix(line[end:], `"`) {
		end++
	}
	completed := line[:start] + matches[0]
	cursor := len(completed)
	if end == len(line) {
		completed += " "
		cursor++
	} else if line[end] == ' ' {
		cursor++
	}
	return completed + line[end:], cursor, matches
}
