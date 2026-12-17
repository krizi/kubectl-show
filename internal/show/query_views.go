package show

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/template"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (s displaySelection) split() (qualifier, name string, err error) {
	prefix, name, qualified := strings.Cut(s.name, "/")
	if qualified {
		if prefix == "" || name == "" || strings.Contains(name, "/") {
			return "", "", fmt.Errorf("invalid %s %q: expected a name or kind/name", s.label(), s.name)
		}
		return prefix, name, nil
	}
	return "", s.name, nil
}

func matchesViewKind(qualifier string, keys []string) bool {
	return slices.Contains(keys, strings.ToLower(qualifier))
}

func (c *Catalog) addView(t *tableView, kind schema.GroupVersionKind, file manifest.Document) error {
	if t.loaded[file.Location()] {
		return nil
	}
	if file.Kind == manifest.Column {
		col, err := readColumn(file)
		if err != nil {
			return err
		}
		if err := t.addColumns([]columnSpec{col}, c.units); err != nil {
			return fmt.Errorf("%s: %w", file.Location(), err)
		}
		t.loaded[file.Location()] = true
		return nil
	}
	var d viewDefinition
	if err := file.DecodeSpec(&d); err != nil {
		return err
	}
	return c.compileView(t, kind, file, d)
}

func (c *Catalog) compileView(t *tableView, kind schema.GroupVersionKind, file manifest.Document, d viewDefinition) error {
	if len(d.Columns) == 0 && len(d.Rows) == 0 && len(d.RelationPaths) == 0 {
		return fmt.Errorf("%s: define at least one column or row group", file.Location())
	}
	if len(d.RelationPaths) > 0 {
		if _, err := c.viewPlan(nil, kind, d.RelationPaths); err != nil {
			return fmt.Errorf("%s: %w", file.Location(), err)
		}
	}
	units, err := c.units.extend(d.Definitions)
	if err == nil && (len(d.Definitions.Units) > 0 || len(d.Definitions.Types) > 0) {
		err = units.validate()
	}
	if err == nil {
		err = c.resolveColumns(d.Columns, kind)
	}
	if err == nil {
		err = t.addColumns(d.Columns, units)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", file.Location(), err)
	}
	for _, group := range d.Rows {
		if group.SelectorMatches != "" {
			i := slices.IndexFunc(t.relations, func(e *orm.Association) bool { return e.ID == group.SelectorMatches && e.Via == "labelSelector" })
			if i == -1 {
				return fmt.Errorf("%s: unknown labelSelector relation %q on %s", file.Location(), group.SelectorMatches, kind.Kind)
			}
			if !slices.ContainsFunc(t.selectorRows, func(e *orm.Association) bool { return e.ID == group.SelectorMatches }) {
				edge := *t.relations[i]
				edge.To = c.PreferredVersion(edge.To)
				t.selectorRows = append(t.selectorRows, &edge)
				t.fullObject = t.fullObject || !edge.MetadataOnly
			}
			continue
		}
		columnKind := kind
		if group.Virtual != nil {
			columnKind, err = group.Virtual.GVK()
			if err != nil {
				return fmt.Errorf("%s: %w", file.Location(), err)
			}
		}
		if err := c.resolveColumns(group.Columns, columnKind); err != nil {
			return fmt.Errorf("%s: rows %q: %w", file.Location(), group.Label, err)
		}
		if err := t.addRowGroup(group, c.Scopes[kind], units); err != nil {
			return fmt.Errorf("%s: rows %q: %w", file.Location(), group.Label, err)
		}
	}
	if err := file.Validate(); err != nil {
		return err
	}
	t.loaded[file.Location()] = true
	return nil
}

func (t *tableView) addReferenceColumn(spec columnSpec, render *template.Template) error {
	if spec.Path != "" || len(spec.Paths) > 0 || spec.Type != "" {
		return fmt.Errorf("column %q: relation selects the value and its format", spec.Header)
	}
	key := columnKey{header: spec.Header, paths: "objectRef:" + spec.Relation, render: spec.Render}
	for _, edge := range t.relations {
		if edge.ID != spec.Relation {
			continue
		}
		if edge.Via != "objectRef" {
			return fmt.Errorf("column %q: relation %q must use objectRef", spec.Header, spec.Relation)
		}
		if !t.registerColumn(key, nil) {
			return nil
		}
		t.fields = append(t.fields, treeColumn{header: spec.Header, render: render, column: len(t.headers), field: edge.Paths[0], reference: edge})
		t.headers = append(t.headers, spec.Header)
		t.fullObject = t.fullObject || !edge.MetadataOnly
		return nil
	}
	return fmt.Errorf("column %q: unknown objectRef relation %q", spec.Header, spec.Relation)
}

func (t *tableView) needsObject() bool { return t.fullObject || len(t.virtualChildren) > 0 }

type viewLevel struct {
	kind  schema.GroupVersionKind
	keys  []string
	files map[string]viewSet
	view  *tableView
	used  map[displayColumn]int
}

// A shared column can display a different unit for each row. Repeated
// headers within one kind remain distinct, as do different dimensions.
type displayColumn struct {
	header, family string
}

type displaySlot struct {
	displayColumn
	occurrence int
}

type queryLayout struct {
	headers []string
	slots   map[displaySlot]int
}

func (l *queryLayout) addView(c *Catalog, level *viewLevel, file manifest.Document) error {
	start := len(level.view.fields)
	if err := c.addView(level.view, level.kind, file); err != nil {
		return err
	}
	l.placeFields(level, level.view.fields[start:])
	return nil
}

func (l *queryLayout) placeFields(level *viewLevel, fields []treeColumn) {
	indices := make(map[int]int)
	for i := range fields {
		f := &fields[i]
		local := f.column
		if local <= nameColumn {
			continue
		}
		col, ok := indices[local]
		if !ok {
			style := displayColumn{header: f.header}
			if f.format != nil {
				style.family = f.format.family
			}
			slot := displaySlot{style, level.used[style]}
			level.used[style]++
			col, ok = l.slots[slot]
			if !ok {
				col = len(l.headers)
				l.slots[slot] = col
				l.headers = append(l.headers, f.header)
			}
			indices[local] = col
		}
		f.column = col
	}
}

func (c *Catalog) queryTables(plan *queryPlan, selections []displaySelection) (map[schema.GroupVersionKind]*tableView, error) {
	return c.buildQueryTables(plan, selections, true)
}

func (c *Catalog) buildQueryTables(plan *queryPlan, selections []displaySelection, requireMatch bool) (map[schema.GroupVersionKind]*tableView, error) {
	views := make(map[schema.GroupVersionKind]*tableView)
	available := map[string]viewSet{manifest.View: {}, manifest.Column: {}}
	var levels []viewLevel
	for i, kind := range plan.Kinds {
		if !plan.Visible[i] || views[kind] != nil {
			continue
		}
		resource := c.ResourceForKind(kind)
		if m := plan.Mappings[kind]; m != nil {
			resource = m.Resource.GroupResource()
		}
		keys, viewFiles := c.viewsForResource(kind, resource)
		files := map[string]viewSet{manifest.View: viewFiles, manifest.Column: c.kindColumns.effective(kind)}
		for category, defs := range files {
			maps.Copy(available[category], defs)
		}
		t := c.tableForKind(kind)
		views[kind] = t
		levels = append(levels, viewLevel{kind, keys, files, t, make(map[displayColumn]int)})
	}
	base := newTableView()
	layout := queryLayout{base.headers, make(map[displaySlot]int)}
	if plan.showRelationNames {
		for _, t := range views {
			t.relationColumn = len(layout.headers)
		}
		layout.headers = append(layout.headers, "RELATION")
	}
	if len(selections) == 0 {
		for i := range levels {
			level := &levels[i]
			for _, name := range c.defaultViews.ForKind(level.kind.GroupKind()) {
				files := level.files[manifest.View]
				file, ok := files[name]
				if !ok {
					return nil, fmt.Errorf("unknown default view %q for %s (available: %s)", name, level.kind.GroupKind(), strings.Join(files.names(), ", "))
				}
				if err := layout.addView(c, level, file); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, selection := range selections {
		qualifier, name, err := selection.split()
		if err != nil {
			return nil, err
		}
		var qualified schema.GroupVersionKind
		if qualifier != "" && plan.Mapper != nil {
			// Discovery also resolves short names and custom plural forms.
			qualified, _ = c.ResolveQueryKind(plan.Mapper, qualifier)
		}
		matched := false
		for i := range levels {
			level := &levels[i]
			if !qualified.Empty() && qualified != level.kind {
				continue
			}
			if qualified.Empty() && qualifier != "" && !matchesViewKind(qualifier, level.keys) {
				continue
			}
			file, ok := level.files[selection.category][name]
			if !ok {
				continue
			}
			matched = true
			if err := layout.addView(c, level, file); err != nil {
				return nil, err
			}
		}
		if !matched && requireMatch {
			return nil, fmt.Errorf("unknown %s %q on the visible query kinds (available: %s)", selection.label(), selection.name, strings.Join(available[selection.category].names(), ", "))
		}
	}
	var identity identityColumns
	for _, t := range views {
		identity.kind = identity.kind || t.identity.kind
		identity.namespace = identity.namespace || t.identity.showNamespace()
	}
	for _, t := range views {
		t.headers = layout.headers
		t.identity = identity
	}
	return views, nil
}
