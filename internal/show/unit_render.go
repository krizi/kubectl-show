package show

import (
	"fmt"
	"maps"
	"reflect"
	"text/template"
	"text/template/parse"
)

func parseUnitRender(name, source string, colors map[string]string) (*template.Template, error) {
	t, err := parseRender(name, source, colors)
	if err != nil {
		return nil, err
	}
	for _, part := range t.Templates() {
		var missing string
		if !checkRenderNodes(part.Root, func(node parse.Node) bool {
			if call, ok := node.(*parse.TemplateNode); ok && t.Lookup(call.Name) == nil {
				missing = call.Name
				return false
			}
			return true
		}) {
			return nil, fmt.Errorf("%s render: undefined template %q", name, missing)
		}
	}
	if err := validateUnitRender(t, make(map[*template.Template]bool)); err != nil {
		return nil, err
	}
	return t, nil
}

// A named template starts with both dot and $ set to its argument. Only check
// its fields as renderContext members when an invocation passes that context.
func validateUnitRender(t *template.Template, seen map[*template.Template]bool) error {
	if seen[t] {
		return nil
	}
	seen[t] = true
	// Assignment can change a variable outside the current branch. Only track
	// lexical bindings for names that cannot be reassigned at runtime.
	assigned := make(map[string]bool)
	checkRenderNodes(t.Root, func(n parse.Node) bool {
		if pipe, ok := n.(*parse.PipeNode); ok && pipe.IsAssign {
			for _, decl := range pipe.Decl {
				assigned[decl.Ident[0]] = true
			}
		}
		return true
	})
	scope := unitRenderScope{dot: true, roots: map[string]bool{"$": !assigned["$"]}, assigned: assigned}
	return scope.checkList(t, t.Root, seen)
}

type unitRenderScope struct {
	dot      bool
	roots    map[string]bool
	assigned map[string]bool
}

func (s unitRenderScope) isRoot(node parse.Node) bool {
	switch n := node.(type) {
	case *parse.DotNode:
		return s.dot
	case *parse.VariableNode:
		return len(n.Ident) == 1 && s.roots[n.Ident[0]]
	case *parse.CommandNode:
		return len(n.Args) == 1 && s.isRoot(n.Args[0])
	case *parse.PipeNode:
		return n != nil && len(n.Cmds) == 1 && s.isRoot(n.Cmds[0])
	}
	return false
}

func (s unitRenderScope) bind(pipe *parse.PipeNode, isRange bool) unitRenderScope {
	if pipe == nil || len(pipe.Decl) == 0 || pipe.IsAssign {
		return s
	}
	root := !isRange && s.isRoot(pipe)
	s.roots = maps.Clone(s.roots)
	for _, decl := range pipe.Decl {
		name := decl.Ident[0]
		s.roots[name] = root && !s.assigned[name]
	}
	return s
}

func (s unitRenderScope) checkList(t *template.Template, list *parse.ListNode, seen map[*template.Template]bool) error {
	if list == nil {
		return nil
	}
	for _, node := range list.Nodes {
		var pipe *parse.PipeNode
		var branch *parse.BranchNode
		childDot := s.dot
		switch n := node.(type) {
		case *parse.ActionNode:
			pipe = n.Pipe
		case *parse.IfNode:
			branch = &n.BranchNode
		case *parse.WithNode:
			branch = &n.BranchNode
			childDot = s.isRoot(n.Pipe)
		case *parse.RangeNode:
			branch = &n.BranchNode
			childDot = false
		case *parse.TemplateNode:
			pipe = n.Pipe
			if s.isRoot(pipe) {
				if called := t.Lookup(n.Name); called != nil {
					if err := validateUnitRender(called, seen); err != nil {
						return err
					}
				}
			}
		default:
			continue
		}
		if branch != nil {
			pipe = branch.Pipe
		}
		if pipe != nil {
			if field := s.unknownField(pipe); field != "" {
				return fmt.Errorf("%s render: unknown unit field or method %q", t.Name(), field)
			}
		}
		if branch == nil {
			s = s.bind(pipe, false)
			continue
		}
		_, isRange := node.(*parse.RangeNode)
		inner := s.bind(pipe, isRange)
		if err := inner.checkList(t, branch.ElseList, seen); err != nil {
			return err
		}
		inner.dot = childDot
		if err := inner.checkList(t, branch.List, seen); err != nil {
			return err
		}
	}
	return nil
}

func (s unitRenderScope) unknownField(pipe *parse.PipeNode) string {
	var unknown string
	checkRenderNodes(pipe, func(node parse.Node) bool {
		var fields []string
		switch n := node.(type) {
		case *parse.FieldNode:
			if s.dot {
				fields = n.Ident
			}
		case *parse.VariableNode:
			if s.roots[n.Ident[0]] {
				fields = n.Ident[1:]
			}
		case *parse.ChainNode:
			if s.isRoot(n.Node) {
				fields = n.Field
			}
		}
		if len(fields) == 0 {
			return true
		}
		name := fields[0]
		if field, ok := reflect.TypeFor[renderContext]().FieldByName(name); ok && field.IsExported() {
			return true
		}
		if _, ok := reflect.TypeFor[*renderContext]().MethodByName(name); ok {
			return true
		}
		unknown = name
		return false
	})
	return unknown
}
