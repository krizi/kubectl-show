package show

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/jsonpath"
)

type tableView struct {
	tree            *viewTree
	catalog         *Catalog
	render          *template.Template
	kind            schema.GroupVersionKind
	headers         []string
	fields          []treeColumn
	identity        identityColumns
	nameRendered    bool
	seen            map[columnKey][]*valueFormatter
	relations       []*orm.Association
	selectorRows    []*orm.Association
	relationColumn  int
	groups          []*tableRowGroup
	loaded          map[string]bool
	fullObject      bool
	virtualChildren []*tableView
	showChildKind   bool
}

type identityColumns struct {
	kind, namespace, name bool
	defaultNamespace      bool
}

func (i identityColumns) showNamespace() bool { return i.namespace || (i.defaultNamespace && !i.name) }

type columnKey struct {
	header, paths, family, render string
	input                         string
	group                         *tableRowGroup
}

func newColumnKey(spec columnSpec, f *valueFormatter, group *tableRowGroup) columnKey {
	key := columnKey{header: spec.Header, group: group, render: spec.Render}
	if f != nil {
		key.family = f.family
		if f.input != nil {
			key.input = f.input.ID
		}
	}
	return key
}

// Local views can override a unit's factor or presentation for the same
// source field. Deduplicate only when both views interpret and render it alike.
func (t *tableView) registerColumn(key columnKey, format *valueFormatter) bool {
	for _, other := range t.seen[key] {
		if format == nil || format.sameUnits(other) {
			return false
		}
	}
	t.seen[key] = append(t.seen[key], format)
	return true
}

func (f *valueFormatter) sameUnits(other *valueFormatter) bool {
	if f.fallback != nil && f.needsFallback() || other.fallback != nil && other.needsFallback() {
		if f.fallback == nil || other.fallback == nil || !sameDisplayRange(*f.fallback, *other.fallback) {
			return false
		}
	}
	return f.orientation == other.orientation && f.signed == other.signed &&
		slices.EqualFunc(f.ranges, other.ranges, sameDisplayRange) &&
		slices.EqualFunc(f.suffixes, other.suffixes, func(a, b *unit) bool {
			return a.ID == b.ID && a.toSource == b.toSource && compareBounds(a.factor, b.factor) == 0
		})
}

func sameDisplayRange(a, b displayRange) bool {
	u, v := a.unit, b.unit
	return a.decimals == b.decimals && compareBounds(a.from, b.from) == 0 && compareBounds(a.to, b.to) == 0 &&
		u.ID == v.ID && u.Label == v.Label && u.Icon == v.Icon && u.Render == v.Render &&
		u.Orientation == v.Orientation && u.fromSource == v.fromSource && compareBounds(u.factor, v.factor) == 0
}

type treeColumn struct {
	render       *template.Template
	metric       *metricColumn
	header       string
	arrays       []orm.CollectionPath
	field        *jsonpath.JSONPath
	emptyGuard   []string
	format       *valueFormatter
	column       int
	alternatives bool
	reference    *orm.Association
	group        *tableRowGroup
}

func (c *Catalog) tableForKind(kind schema.GroupVersionKind) *tableView {
	t := newTableView()
	t.kind, t.catalog, t.relations = kind, c, c.RelationsByKind.ForKind(kind)
	t.identity.defaultNamespace = c.ScopeForKind(kind).Name() == meta.RESTScopeNameNamespace
	t.render = c.resourceRender(kind)
	t.fullObject = t.render != nil && !metadataOnlyRender(t.render)
	return t
}

func newTableView() *tableView {
	return &tableView{
		headers:  []string{"EVENT", "KIND", "NAMESPACE", "NAME"},
		identity: identityColumns{defaultNamespace: true},
		seen:     make(map[columnKey][]*valueFormatter),
		loaded:   make(map[string]bool),
	}
}

// Two views can select different columns of the same projected rows. Store
// indices into the table's fields so query layout can remap their positions.
type tableRowGroup struct {
	definition rowGroupSpec
	projection *orm.RowProjection
	fields     []int
}

func (t *tableView) addRowGroup(spec rowGroupSpec, scopes map[string]*orm.RowScope, units unitRegistry) error {
	columns := spec.Columns
	spec.Columns = nil
	if len(columns) == 0 {
		columns = []columnSpec{{Header: "SOURCE", Path: ".source"}, {Header: "VALUE", Path: ".value"}}
	}
	for _, group := range t.groups {
		if reflect.DeepEqual(group.definition, spec) {
			return t.addGroupColumns(columns, units, group)
		}
	}
	var projection *orm.RowProjection
	if spec.Virtual != nil {
		kind, err := spec.Virtual.GVK()
		if err != nil {
			return err
		}
		local := t.catalog.Virtual[kind]
		if local == nil || local.Projection == nil || t.catalog.DefinitionOf(t.kind) != t.catalog.DefinitionOf(local.Root) {
			return fmt.Errorf("unknown virtual projection %s on %s", kind, t.kind)
		}
		if spec.Under != "" || spec.Label != "" || spec.MergeBy != "" || spec.Sources != nil {
			return fmt.Errorf("a virtual row group takes its sources and owner from its resource")
		}
		projection = local.Projection
	} else {
		var err error
		projection, err = orm.CompileRowProjection(spec.ProjectionSpec, scopes, t.relations)
		if err != nil {
			return err
		}
	}
	group := &tableRowGroup{definition: spec, projection: projection}
	t.groups = append(t.groups, group)
	t.fullObject = t.fullObject || !projection.MetadataOnly
	return t.addGroupColumns(columns, units, group)
}

func (t *tableView) addColumns(specs []columnSpec, units unitRegistry) error {
	return t.addGroupColumns(specs, units, nil)
}

func (t *tableView) addGroupColumns(specs []columnSpec, units unitRegistry, group *tableRowGroup) error {
	for _, spec := range specs {
		if err := spec.checkRemovedUnit(units); err != nil {
			return err
		}
		if strings.TrimSpace(spec.Header) == "" || strings.ContainsFunc(spec.Header, unicode.IsControl) {
			return fmt.Errorf("invalid column header %q", spec.Header)
		}
		var render *template.Template
		if spec.Render != "" {
			var err error
			render, err = parseRender(spec.Header, spec.Render, units.colors)
			if err != nil {
				return err
			}
			// A column can be shared by kinds which lack one of its optional fields.
			render.Option("missingkey=default")
			t.fullObject = t.fullObject || !metadataOnlyRender(render)
		}
		if spec.Target != "" || spec.Query != nil || spec.Scope != "" {
			if err := t.addMetricColumn(spec, units, group, render); err != nil {
				return fmt.Errorf("column %q: %w", spec.Header, err)
			}
			continue
		}
		if spec.Relation != "" {
			if group != nil {
				return fmt.Errorf("column %q: select the relation in the row source and use a path in the column", spec.Header)
			}
			if err := t.addReferenceColumn(spec, render); err != nil {
				return err
			}
			continue
		}
		paths := spec.Paths
		computed := render != nil && spec.Path == "" && spec.Paths == nil && spec.Type == ""
		if spec.Path != "" && len(paths) == 0 {
			paths = []string{spec.Path}
		} else if computed {
			paths = []string{""}
		} else if len(paths) == 0 || spec.Path != "" {
			return fmt.Errorf("column %q needs either path or paths", spec.Header)
		}
		f, err := units.formatter(spec.Type)
		if err != nil {
			return fmt.Errorf("column %s: %w", spec.Header, err)
		}
		key := newColumnKey(spec, f, group)
		var fields []treeColumn
		var visible bool
		for _, path := range paths {
			c, suffix := treeColumn{header: spec.Header}, ""
			if !computed {
				c, suffix, err = compileField(spec.Header, path)
				if err != nil {
					return fmt.Errorf("column %s: %w", spec.Header, err)
				}
			}
			c.render = render
			if !computed && group == nil && !orm.MetadataField(path) {
				t.fullObject = true
			}
			for _, a := range c.arrays {
				key.paths += strconv.Quote(a.Key) + "[*]"
			}
			key.paths += strconv.Quote(suffix) + ";"
			c.format = f
			c.group = group
			c.alternatives = len(paths) > 1
			c.column = len(t.headers)
			if f == nil && c.isIdentity(suffix) {
				c.column = -1
				if group == nil && len(c.arrays) == 0 {
					switch spec.Header {
					case "KIND":
						t.identity.kind = true
					case "NAMESPACE":
						t.identity.namespace = true
					case "NAME":
						t.identity.name = true
					}
				}
				if render != nil {
					switch spec.Header {
					case "NAMESPACE":
						c.column = namespaceColumn
					case "KIND":
						c.column = kindColumn
					default:
						c.column = nameColumn
						if group == nil && len(c.arrays) == 0 {
							t.nameRendered = true
						}
					}
				}
			} else {
				visible = true
			}
			fields = append(fields, c)
		}
		if !t.registerColumn(key, f) {
			continue
		}
		if visible {
			t.headers = append(t.headers, spec.Header)
		}
		if group != nil {
			for i := range fields {
				group.fields = append(group.fields, len(t.fields)+i)
			}
		}
		t.fields = append(t.fields, fields...)
	}
	return nil
}

func (c treeColumn) isIdentity(suffix string) bool {
	if len(c.arrays) == 0 {
		if c.group != nil {
			return c.header == "NAME" && suffix == ".name"
		}
		return c.header == "NAME" && suffix == ".metadata.name" ||
			c.header == "NAMESPACE" && suffix == ".metadata.namespace" ||
			c.header == "KIND" && suffix == ".kind"
	}
	// A template on the whole list member can name its tree row, including a scalar.
	if c.header == "NAME" && c.render != nil && suffix == "@" {
		return true
	}
	a := c.arrays[len(c.arrays)-1].Fields
	group := collectionLabel(a[len(a)-1])
	return suffix == ".name" && (c.header == "NAME" ||
		strings.EqualFold(c.header, strings.ReplaceAll(group, " ", "_")) ||
		c.header == "CONTAINER" && (group == "Init container" || group == "Ephemeral container"))
}

func (c treeColumn) value(data any, now time.Time) (displayCell, bool, error) {
	cell := missingCell(c.format)
	if c.field == nil {
		return displayCell{}, true, nil
	}
	if data == nil || c.reference != nil && !c.reference.MatchesSource(data) {
		return cell, false, nil
	}
	if c.emptyGuard != nil {
		if items, ok := orm.FieldAt(data, c.emptyGuard).([]any); ok && len(items) == 0 {
			return cell, false, nil
		}
	}
	results, err := c.field.FindResults(data)
	if err != nil {
		return cell, false, fmt.Errorf("column %s: %w", c.header, err)
	}
	var values []string
	var buf bytes.Buffer
	for _, group := range results {
		for i, result := range group {
			if result.Interface() == nil {
				continue
			}
			if c.reference != nil {
				target, name, err := orm.ReadObjectRef(result.Interface(), c.reference.DefaultGroupFor(result.Interface()), c.reference.DefaultKind)
				if err != nil {
					return cell, false, fmt.Errorf("column %s: %w", c.header, err)
				}
				if name != "" {
					values = append(values, orm.SingleLine(target.Kind+"/"+name))
				}
				continue
			}
			buf.Reset()
			if err := c.field.PrintResults(&buf, group[i:i+1]); err != nil {
				return cell, false, fmt.Errorf("column %s: %w", c.header, err)
			}
			value := orm.SingleLine(buf.String())
			if c.format != nil {
				formatted, err := c.format.formatCellAt(buf.String(), now)
				if err != nil {
					return cell, false, fmt.Errorf("column %s: %w", c.header, err)
				}
				value = formatted.value
				cell.category = formatted.category
				align := formatted.alignment
				if len(values) == 0 {
					cell.alignment = align
				} else if cell.alignment != align {
					// A JSONPath can return multiple values in one cell.
					cell.alignment = cellAlignment(c.format.orientation)
				}
			}
			values = append(values, value)
		}
	}
	if len(values) == 0 {
		return cell, false, nil
	}
	cell.value = strings.Join(values, ", ")
	return cell, true, nil
}

func compileField(header, original string) (treeColumn, string, error) {
	field, tail, err := orm.CompileField(header, original)
	return treeColumn{header: header, arrays: field.Arrays, field: field.Field, emptyGuard: field.EmptyGuard}, tail, err
}
