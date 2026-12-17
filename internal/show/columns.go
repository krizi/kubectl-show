package show

import (
	"fmt"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type columnDefinition struct {
	displayIdentity `yaml:",inline"`
	Column          columnSpec `yaml:"column"`
}

func readColumn(doc manifest.Document) (columnSpec, error) {
	var d columnDefinition
	if err := doc.DecodeSpec(&d); err != nil {
		return columnSpec{}, err
	}
	if d.Column.Ref != "" {
		return columnSpec{}, fmt.Errorf("%s: a Column must define its value source", doc.Location())
	}
	return d.Column, doc.Validate()
}

func (c *Catalog) resolveColumns(columns []columnSpec, kind schema.GroupVersionKind) error {
	var files viewSet
	for i, col := range columns {
		if col.Ref == "" {
			continue
		}
		if files == nil {
			files = c.kindColumns.effective(kind)
		}
		doc, ok := files[col.Ref]
		if !ok {
			return fmt.Errorf("unknown column %q for %s", col.Ref, kind.GroupKind())
		}
		resolved, err := readColumn(doc)
		if err != nil {
			return err
		}
		columns[i] = resolved
	}
	return nil
}

type displaySelection struct {
	category string
	name     string
}

func displaySelections(views, columns []string) []displaySelection {
	names := make([]displaySelection, 0, len(views)+len(columns))
	for _, name := range views {
		names = append(names, displaySelection{manifest.View, name})
	}
	for _, name := range columns {
		names = append(names, displaySelection{manifest.Column, name})
	}
	return names
}

func (s displaySelection) label() string {
	if s.category == manifest.View {
		return "layout"
	}
	return strings.ToLower(s.category)
}
