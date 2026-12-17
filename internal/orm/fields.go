package orm

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/jsonpath"
)

func MetadataField(path string) bool {
	nodes, err := pathNodes(NormalizePath(path))
	if err != nil || len(nodes) == 0 {
		return false
	}
	field, ok := nodes[0].(*jsonpath.FieldNode)
	return ok && (field.Value == "metadata" || field.Value == "kind" || field.Value == "apiVersion")
}

func ResourceViewKeys(kind schema.GroupVersionKind, resource schema.GroupResource) []string {
	singular := strings.ToLower(kind.Kind)
	var keys []string
	// Accept both the conventional plural and an irregular discovered API name
	// when matching a view qualifier.
	plural, _ := meta.UnsafeGuessKindToResource(kind)
	if resource.Resource != "" && plural.Resource != singular && plural.Resource != resource.Resource {
		keys = append(keys, plural.Resource)
		if kind.Group != "" {
			keys = append(keys, plural.GroupResource().String())
		}
	}
	keys = append(keys, singular)
	if resource.Resource != "" {
		keys = append(keys, resource.Resource, VersionedName(resource.Resource, kind))
	}
	if kind.Group != "" {
		keys = append(keys, singular+"."+kind.Group)
	}
	if resource.Group != "" {
		keys = append(keys, resource.String())
	}
	return keys
}

type ObjectGetter interface {
	Get(context.Context, schema.GroupVersionKind, string, string, bool) (*unstructured.Unstructured, error)
}

func FieldAt(data any, fields []string) any {
	for _, field := range fields {
		obj, _ := data.(map[string]any)
		data = obj[field]
	}
	return data
}

func MemberName(item any) string {
	obj, _ := item.(map[string]any)
	name, _ := obj["name"].(string)
	return name
}

type CollectionPath struct {
	Fields []string
	Key    string
}

func Collection(fields ...string) CollectionPath {
	return CollectionPath{fields, strings.Join(fields, "\x00")}
}

func NormalizePath(path string) string {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "{") && strings.HasSuffix(path, "}") {
		path = path[1 : len(path)-1]
	}
	path = strings.TrimPrefix(strings.TrimPrefix(path, "$"), "@")
	if path != "" && path[0] != '.' && path[0] != '[' {
		path = "." + path
	}
	return path
}

func pathNodes(path string) ([]jsonpath.Node, error) {
	p, err := jsonpath.Parse("field", "{"+path+"}")
	if err != nil {
		return nil, err
	}
	if len(p.Root.Nodes) == 1 {
		if expr, ok := p.Root.Nodes[0].(*jsonpath.ListNode); ok {
			return expr.Nodes, nil
		}
	}
	return nil, fmt.Errorf("expected a single JSONPath expression, got %q", path)
}

func fieldNames(nodes []jsonpath.Node) ([]string, bool) {
	var fields []string
	for _, node := range nodes {
		f, ok := node.(*jsonpath.FieldNode)
		if !ok {
			return nil, false
		}
		fields = append(fields, f.Value)
	}
	return fields, len(fields) > 0
}

func CompileField(header, original string) (FieldPath, string, error) {
	var c FieldPath
	if strings.TrimSpace(original) == "" {
		return c, "", fmt.Errorf("empty field path")
	}
	path := NormalizePath(original)
	// Ask Kubernetes to interpret each prospective collection prefix. This treats
	// quoted keys and dot notation identically and leaves filters and unions intact.
	for i := 0; i < len(path); i++ {
		if path[i] != ']' {
			continue
		}
		prefix := path[:i+1]
		if !strings.HasSuffix(prefix, "[*]") && !strings.HasSuffix(prefix, "[:]") && !strings.HasSuffix(prefix, "[]") {
			continue
		}
		nodes, err := pathNodes(prefix)
		if err != nil || len(nodes) < 2 {
			continue
		}
		end, ok := nodes[len(nodes)-1].(*jsonpath.ArrayNode)
		fields, plain := fieldNames(nodes[:len(nodes)-1])
		if !ok || !plain || end.Params[0].Known || end.Params[1].Known || end.Params[2].Known {
			continue
		}
		c.Arrays = append(c.Arrays, Collection(fields...))
		path, i = path[i+1:], -1
	}
	if path == "" {
		path = "@"
	}
	nodes, err := pathNodes(path)
	if err != nil {
		return c, "", err
	}
	for i, node := range nodes {
		index, ok := node.(*jsonpath.ArrayNode)
		if ok && index.Params[0].Value == -1 && index.Params[1].Derived {
			c.EmptyGuard, _ = fieldNames(nodes[:i])
			break
		}
	}
	c.Field = jsonpath.New(header).AllowMissingKeys(true)
	if err := c.Field.Parse("{" + path + "}"); err != nil {
		return c, "", err
	}
	if fields, plain := fieldNames(nodes); plain {
		escape := strings.NewReplacer("\\", "\\\\", ".", "\\.")
		for i, name := range fields {
			fields[i] = escape.Replace(name)
		}
		path = "." + strings.Join(fields, ".")
	}
	return c, path, nil
}

func SingleLine(s string) string {
	if strings.ContainsFunc(s, unicode.IsControl) {
		return strconv.Quote(s)
	}
	return s
}

type FieldPath struct {
	Arrays     []CollectionPath
	Field      *jsonpath.JSONPath
	EmptyGuard []string
}
