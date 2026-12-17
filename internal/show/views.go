package show

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"text/template"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/metrics"
	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type viewSet map[string]manifest.Document

type definitionsByKind map[schema.GroupVersionKind]viewSet

type displayIdentity struct {
	Name         string         `json:"name" yaml:"name"`
	ResourceRef  *orm.KindSpec  `json:"resourceRef" yaml:"resourceRef"`
	ResourceRefs []orm.KindSpec `json:"resourceRefs" yaml:"resourceRefs"`
}

type viewDefinition struct {
	displayIdentity `yaml:",inline"`
	Definitions     definitions    `yaml:",inline"`
	Columns         []columnSpec   `yaml:"columns"`
	Rows            []rowGroupSpec `yaml:"rows"`
	RelationPaths   [][]string     `yaml:"relationPaths"`
}

type columnSpec struct {
	Ref        string           `yaml:"ref"`
	Header     string           `yaml:"header"`
	Render     string           `yaml:"render"`
	Path       string           `yaml:"path"`
	Paths      []string         `yaml:"paths"`
	Type       string           `yaml:"type"`
	LegacyUnit yaml.Node        `yaml:"unit"` // Retained only to diagnose old views, including an explicit null.
	Relation   string           `yaml:"relation"`
	Target     string           `yaml:"target"`
	Scope      string           `yaml:"scope"`
	Query      *metricQuerySpec `yaml:"query"`
}

func (s columnSpec) checkRemovedUnit(units unitRegistry) error {
	if s.LegacyUnit.Kind == 0 {
		return nil
	}
	family := "<family>"
	if t, ok := units.types[s.Type]; ok {
		family = t.UnitType
	}
	return fmt.Errorf("column %q (line %d): remove 'unit' from the column, set its 'type' and configure units.%s in the plugin config", s.Header, s.LegacyUnit.Line, family)
}

// LoadCatalog overlays the user catalog and then the configured project catalogs.
func LoadCatalog(bundled fs.FS, settings pluginconfig.Config) (*Catalog, error) {
	dirs, err := settings.CatalogDirectories()
	if err != nil {
		return nil, err
	}
	return loadCatalog(bundled, dirs, settings)
}

// LayoutNames lists resource table layouts in the effective catalog.
func (c *Catalog) LayoutNames(resource string) ([]string, error) {
	return c.displayNames(resource, c.kindViews)
}

func (c *Catalog) ColumnNames(resource string) ([]string, error) {
	return c.displayNames(resource, c.kindColumns)
}

func (c *Catalog) displayNames(resource string, definitions definitionsByKind) ([]string, error) {
	entries, err := displayEntries(c.RelationIndex(), resource, definitions)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(entries)), nil
}

type displayEntry struct {
	kind schema.GroupVersionKind
	file manifest.Document
}

func displayEntries(index *orm.RelationIndex, resource string, definitions definitionsByKind) (map[string]displayEntry, error) {
	entries := make(map[string]displayEntry)
	if resource != "" {
		kind, err := index.Resolve(resource)
		if err != nil {
			return nil, err
		}
		for name, file := range definitions.effective(kind) {
			entries[name] = displayEntry{kind, file}
		}
		return entries, nil
	}
	for kind, files := range definitions {
		prefix := ""
		if !kind.Empty() {
			prefix = displayQualifier(index, kind) + "/"
		}
		for name, file := range files {
			entries[prefix+name] = displayEntry{kind, file}
		}
	}
	return entries, nil
}

func displayQualifier(index *orm.RelationIndex, kind schema.GroupVersionKind) string {
	name := strings.ToLower(kind.Kind)
	if resolved, err := index.Resolve(name); err == nil && resolved == kind {
		return name
	}
	return orm.VersionedName(kind.Kind, kind)
}

// ViewColumns describes the rendered headers and the named columns a view references.
type ViewColumns struct {
	Name       string
	Headers    []string
	References []string
}

// DescribeLayouts lists each layout's single-resource table headers in display order.
func (c *Catalog) DescribeLayouts(resource string, showKind bool) ([]ViewColumns, error) {
	index := c.RelationIndex()
	entries, err := displayEntries(index, resource, c.kindViews)
	if err != nil {
		return nil, err
	}
	var result []ViewColumns
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		var def viewDefinition
		if err := entry.file.DecodeSpec(&def); err != nil {
			return nil, err
		}
		// Compilation replaces references with their effective definitions.
		row := ViewColumns{Name: orm.SingleLine(name), References: def.columnReferences(index)}
		view := c.tableForKind(entry.kind)
		if err := c.compileView(view, entry.kind, entry.file, def); err != nil {
			return nil, err
		}
		printer := tablePrinter{showKind: showKind || view.identity.kind, hideNamespace: !view.identity.showNamespace()}
		for i, header := range view.headers {
			if printer.visible(i) {
				row.Headers = append(row.Headers, header)
			}
		}
		result = append(result, row)
	}
	return result, nil
}

func (d viewDefinition) columnReferences(index *orm.RelationIndex) []string {
	var refs []string
	add := func(columns []columnSpec, prefix string) {
		for _, col := range columns {
			if col.Ref != "" {
				refs = append(refs, orm.SingleLine(prefix+col.Ref))
			}
		}
	}
	add(d.Columns, "")
	for _, group := range d.Rows {
		prefix := ""
		if group.Virtual != nil {
			kind := schema.FromAPIVersionAndKind(group.Virtual.APIVersion, group.Virtual.Kind)
			prefix = displayQualifier(index, kind) + "/"
		}
		add(group.Columns, prefix)
	}
	return refs
}

// LayoutNamesForKind lists the effective views for an exact kind in the offline catalog.
func (c *Catalog) LayoutNamesForKind(kind schema.GroupVersionKind) []string {
	return c.effectiveViews(kind).names()
}

func (v viewSet) names() []string { return slices.Sorted(maps.Keys(v)) }

func (c *Catalog) viewsForResource(kind schema.GroupVersionKind, resource schema.GroupResource) ([]string, viewSet) {
	keys := orm.ResourceViewKeys(kind, resource)
	keys = append(keys, c.Resources[kind].Aliases(kind)...)
	keys = append(keys, strings.ToLower(orm.VersionedName(kind.Kind, kind)))
	return keys, c.effectiveViews(kind)
}

func (c *Catalog) effectiveViews(kind schema.GroupVersionKind) viewSet {
	return c.kindViews.effective(kind)
}

func (definitions definitionsByKind) effective(kind schema.GroupVersionKind) viewSet {
	views := make(viewSet)
	maps.Copy(views, definitions[schema.GroupVersionKind{}])
	maps.Copy(views, definitions[kind])
	return views
}

func (c *Catalog) tableSelections(keys []string, names []displaySelection, kind schema.GroupVersionKind) (*tableView, error) {
	keys = append(slices.Clone(keys), c.Resources[kind].Aliases(kind)...)
	keys = append(keys, strings.ToLower(orm.VersionedName(kind.Kind, kind)))
	defs := map[string]viewSet{manifest.View: c.effectiveViews(kind), manifest.Column: c.kindColumns.effective(kind)}
	if len(names) == 0 {
		names = displaySelections(c.defaultViews.ForKind(kind.GroupKind()), nil)
	}
	if t, err := c.implicitVirtualTable(kind, names); t != nil || err != nil {
		return t, err
	}
	t := c.tableForKind(kind)
	for _, selection := range names {
		qualifier, name, err := selection.split()
		if err != nil {
			return nil, err
		}
		if qualifier != "" && !matchesViewKind(qualifier, keys) {
			return nil, fmt.Errorf("%s %q does not apply to %s", selection.label(), selection.name, strings.Join(keys, ", "))
		}
		files := defs[selection.category]
		f, ok := files[name]
		if !ok {
			if selection.category == manifest.View {
				if _, saved := c.savedQueries[name]; saved {
					return nil, fmt.Errorf("%q is a saved query, run kubectl orm view %s", name, name)
				}
				return nil, fmt.Errorf("unknown layout %q (list resource layouts with kubectl orm layouts)", name)
			}
			return nil, fmt.Errorf("unknown %s %q (available: %s)", selection.label(), name, strings.Join(files.names(), ", "))
		}
		if err := c.addView(t, kind, f); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// Catalog holds the merged resource, view and unit definitions.
type Catalog struct {
	orm.Catalog
	savedQueries map[string]savedView
	kindViews    definitionsByKind
	viewPaths    map[string][][]string
	kindColumns  definitionsByKind
	defaultViews pluginconfig.Views
	units        unitRegistry
	targets      map[string]*metrics.Target
	renders      map[schema.GroupVersionKind]*template.Template
}
