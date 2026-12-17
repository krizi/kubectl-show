package ormquery

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
)

type source struct{ name, alias string }

type join struct {
	via    string
	on     []string
	source source
	left   bool
}

type Query struct {
	root             source
	joins            []join
	projection, tail []string
}

func (q Query) bareView() bool {
	return q.defaultProjection() && len(q.joins) == 0 && len(q.tail) == 0 && strings.HasPrefix(strings.ToLower(q.root.name), "views.")
}

// FromView selects all published columns of a saved view.
func FromView(name string) Query {
	return Query{root: source{name: "views." + name, alias: "v"}}
}

// SavedView identifies a bare view whose terminal layout can be applied to the result.
func (q Query) SavedView() (string, bool) {
	if !q.bareView() {
		return "", false
	}
	return q.root.name[len("views."):], true
}

var ormToken = regexp.MustCompile(`^(\s+|'(?:''|[^'])*'|"(?:""|[^"])*"|[A-Za-z_][A-Za-z0-9_]*|[0-9]+(?:\.[0-9]+)?|<>|!=|<=|>=|==|\|\||[,.()=<>+*/%-])`)

func sqlID(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func sqlString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func ormWord(s string) bool { return orm.IsIdentifier(s) || strings.HasPrefix(s, `"`) }

func unquoteID(s string) string {
	if strings.HasPrefix(s, `"`) {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func keyword(t []string, i int, word string) bool { return i < len(t) && strings.EqualFold(t[i], word) }

func Clause(s string) bool {
	return slices.Contains([]string{"FROM", "JOIN", "LEFT", "INNER", "WHERE", "GROUP", "ORDER", "LIMIT", "HAVING", "SELECT", "OUTER", "ON", "OFFSET", "UNION", "VIA"}, strings.ToUpper(s))
}

func Parse(expr string) (Query, error) {
	var q Query
	var t []string
	for expr != "" {
		tok := ormToken.FindString(expr)
		if tok == "" {
			return q, fmt.Errorf("invalid query token near %.24q", expr)
		}
		expr = expr[len(tok):]
		if strings.TrimSpace(tok) != "" {
			t = append(t, tok)
		}
	}
	i := 0
	if keyword(t, i, "SELECT") {
		i++
		for i < len(t) && !keyword(t, i, "FROM") {
			q.projection = append(q.projection, t[i])
			i++
		}
		if len(q.projection) == 0 {
			return q, errors.New("SELECT requires columns")
		}
	}
	if !keyword(t, i, "FROM") {
		return q, errors.New("expected FROM kind [alias]")
	}
	i++
	parseSource := func() (source, error) {
		if i >= len(t) || !ormWord(t[i]) || Clause(t[i]) {
			return source{}, errors.New("expected an entity or named relation")
		}
		name := unquoteID(t[i])
		i++
		last := name
		for i+1 < len(t) && ormWord(t[i+1]) {
			if t[i] != "." && t[i] != "-" {
				break
			}
			last = unquoteID(t[i+1])
			name += t[i] + last
			i += 2
		}
		if at := strings.LastIndexByte(last, '/'); at >= 0 {
			last = last[at+1:]
		}
		as := keyword(t, i, "AS")
		if as {
			i++
		}
		if i < len(t) && ormWord(t[i]) && !Clause(t[i]) {
			last = unquoteID(t[i])
			i++
		} else if as {
			return source{}, errors.New("AS requires an alias")
		}
		if strings.HasPrefix(strings.ToLower(last), "_orm_") {
			return source{}, errors.New("aliases starting with _orm_ are reserved")
		}
		if last == "" {
			return source{}, errors.New("empty alias")
		}
		return source{name, last}, nil
	}
	var err error
	if q.root, err = parseSource(); err != nil {
		return q, err
	}
	for keyword(t, i, "JOIN") || keyword(t, i, "INNER") || keyword(t, i, "LEFT") {
		left := keyword(t, i, "LEFT")
		if left || keyword(t, i, "INNER") {
			i++
			if left && keyword(t, i, "OUTER") {
				i++
			}
		}
		if !keyword(t, i, "JOIN") {
			return q, errors.New("expected JOIN")
		}
		i++
		target, err := parseSource()
		if err != nil {
			return q, err
		}
		join := join{source: target, left: left}
		if keyword(t, i, "VIA") {
			i++
			if i+2 >= len(t) || !ormWord(t[i]) || t[i+1] != "." || !ormWord(t[i+2]) {
				return q, errors.New("VIA requires alias.relation")
			}
			join.via = unquoteID(t[i]) + "." + unquoteID(t[i+2])
			i += 3
			for i+1 < len(t) && t[i] == "-" && ormWord(t[i+1]) {
				join.via += "-" + unquoteID(t[i+1])
				i += 2
			}
		}
		if keyword(t, i, "ON") {
			i++
			start := i
			for i < len(t) && !Clause(t[i]) {
				i++
			}
			if i == start {
				return q, errors.New("ON requires a join condition")
			}
			join.on = t[start:i]
		}
		q.joins = append(q.joins, join)
	}
	if keyword(t, i, "SELECT") {
		if len(q.projection) > 0 {
			return q, errors.New("duplicate SELECT")
		}
		i++
		for i < len(t) && !Clause(t[i]) {
			q.projection = append(q.projection, t[i])
			i++
		}
		if len(q.projection) == 0 {
			return q, errors.New("SELECT requires columns")
		}
	}
	if i < len(t) && !slices.Contains([]string{"WHERE", "ORDER", "GROUP", "HAVING", "LIMIT"}, strings.ToUpper(t[i])) {
		return q, fmt.Errorf("unexpected query clause %q", t[i])
	}
	q.tail = t[i:]
	expressions := [][]string{q.projection, q.tail}
	for _, join := range q.joins {
		expressions = append(expressions, join.on)
	}
	for _, parts := range expressions {
		for _, v := range parts {
			if slices.Contains([]string{"SELECT", "FROM", "JOIN", "UNION", "INTERSECT", "EXCEPT"}, strings.ToUpper(v)) {
				return q, fmt.Errorf("unexpected %q in query expression", v)
			}
		}
	}
	return q, nil
}

func formatORMTokens(tokens []string) string {
	var out strings.Builder
	for i, t := range tokens {
		if i > 0 && t != "." && t != "," && t != ")" && tokens[i-1] != "." && tokens[i-1] != "(" {
			out.WriteByte(' ')
		}
		out.WriteString(t)
	}
	return out.String()
}

func (q Query) defaultProjection() bool {
	return len(q.projection) == 0 || (len(q.projection) == 1 && q.projection[0] == "*")
}
