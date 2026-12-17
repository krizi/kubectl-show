package show

import (
	"fmt"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Terms are in display order. Each arrow starts at the term indexed by parent.
type queryTerm struct {
	name      string
	parent    int
	direction orm.RouteDirection
}

var queryPunctuation = strings.NewReplacer("->", " -> ", "<-", " <- ", "(", " ( ", ")", " ) ", ",", " , ")

func parseQuery(expression string) ([]queryTerm, error) {
	tokens := strings.Fields(queryPunctuation.Replace(expression))
	pos := 0
	peek := func() string {
		if pos == len(tokens) {
			return ""
		}
		return tokens[pos]
	}
	var terms []queryTerm
	add := func(parent int, direction orm.RouteDirection) error {
		name := peek()
		if len(validation.IsDNS1123Subdomain(strings.ToLower(name))) != 0 {
			return fmt.Errorf("invalid resource %q in --query %q: expected a resource name", name, expression)
		}
		terms = append(terms, queryTerm{name, parent, direction})
		pos++
		return nil
	}
	if err := add(-1, orm.ForwardOnly); err != nil {
		return nil, err
	}
	type fork struct {
		parent    int
		direction orm.RouteDirection
	}
	var groups []fork
	arrow := func() orm.RouteDirection {
		token := tokens[pos]
		pos++
		if token == "<-" {
			return orm.ReverseOnly
		}
		return orm.ForwardOnly
	}
	for pos < len(tokens) {
		var branch fork
		switch peek() {
		case "->", "<-":
			branch = fork{len(terms) - 1, arrow()}
			if peek() != "(" {
				if err := add(branch.parent, branch.direction); err != nil {
					return nil, err
				}
				continue
			}
			groups = append(groups, branch)
			pos++
		case ",":
			if len(groups) == 0 {
				return nil, fmt.Errorf("unexpected comma in --query %q: enclose branches in parentheses", expression)
			}
			branch = groups[len(groups)-1]
			pos++
		case ")":
			if len(groups) == 0 {
				return nil, fmt.Errorf("unmatched ')' in --query %q", expression)
			}
			groups = groups[:len(groups)-1]
			pos++
			if next := peek(); next != "" && next != ")" && next != "," {
				return nil, fmt.Errorf("unexpected %q after ')' in --query: put the continuation inside its branch", next)
			}
			continue
		default:
			return nil, fmt.Errorf("unexpected %q in --query %q: expected -> or <-", peek(), expression)
		}
		if peek() == "->" || peek() == "<-" {
			branch.direction = arrow()
		}
		if err := add(branch.parent, branch.direction); err != nil {
			return nil, err
		}
	}
	if len(groups) != 0 {
		return nil, fmt.Errorf("missing ')' in --query %q", expression)
	}
	return terms, nil
}
