package show

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/krizi/kubectl-orm/internal/metrics"
	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type metricQuerySpec struct {
	PromQL    string   `yaml:"promql"`
	Relations []string `yaml:"relations"`
	Usage     string   `yaml:"usage"`
}

type metricColumn struct {
	target    string
	scope     *orm.RowScope
	template  *metrics.Template
	usage     string
	relations []metricRelation
}

type metricRelation struct {
	name  string
	edges []*orm.Association
}

func (t *tableView) addMetricColumn(spec columnSpec, units unitRegistry, group *tableRowGroup, render *template.Template) error {
	if spec.Target == "" || spec.Query == nil || spec.Path != "" || spec.Paths != nil || spec.Relation != "" {
		return fmt.Errorf("a metric column requires target and query as its value source")
	}
	target := t.catalog.targets[spec.Target]
	if target == nil {
		return fmt.Errorf("unknown target %q", spec.Target)
	}
	q := spec.Query
	m := &metricColumn{target: spec.Target, usage: q.Usage}
	if spec.Scope != "" {
		m.scope = t.catalog.Scopes[t.kind][spec.Scope]
		if m.scope == nil || group != nil {
			return fmt.Errorf("scope %q requires a named resource scope on a top-level column", spec.Scope)
		}
	}
	switch target.Provider {
	case "prometheus":
		if q.Usage != "" || strings.TrimSpace(q.PromQL) == "" {
			return fmt.Errorf("Prometheus requires a promql template")
		}
		var err error
		if m.template, err = metrics.CompileTemplate(q.PromQL); err != nil {
			return err
		}
		if m.relations, err = t.catalog.metricRelations(t.kind, q.Relations); err != nil {
			return err
		}
	case "metricsServer":
		if q.PromQL != "" || q.Relations != nil || (q.Usage != "cpu" && q.Usage != "memory") {
			return fmt.Errorf("Metrics Server requires usage: cpu or memory")
		}
		if group != nil || !t.supportsResourceUsage(m.scope) {
			return fmt.Errorf("Metrics Server supports Pod, Pod container and Node rows")
		}
	default:
		return fmt.Errorf("unsupported provider %q", target.Provider)
	}
	f, err := units.formatter(spec.Type)
	if err != nil {
		return err
	}
	key := newColumnKey(spec, f, group)
	key.paths = fmt.Sprintf("metric:%q %q %q %q %q", m.target, spec.Scope, m.usage, q.PromQL, q.Relations)
	if !t.registerColumn(key, f) {
		return nil
	}
	if group != nil {
		group.fields = append(group.fields, len(t.fields))
	}
	t.fields = append(t.fields, treeColumn{metric: m, header: spec.Header, render: render, group: group, column: len(t.headers), format: f})
	t.headers = append(t.headers, spec.Header)
	// Templates can read any field of the resource, including in conditional branches.
	t.fullObject = t.fullObject || m.template != nil || m.scope != nil
	return nil
}

func (t *tableView) supportsResourceUsage(scope *orm.RowScope) bool {
	kind := t.kind
	if v := t.catalog.Virtual[kind]; v != nil {
		// A virtual collection member already identifies its row on the
		// backing object. Env projections and nested row scopes have no sample.
		if v.Scope == nil || scope != nil {
			return false
		}
		kind, scope = v.Root, v.Scope
	}
	switch kind {
	case schema.GroupVersionKind{Version: "v1", Kind: "Pod"}:
		return scope == nil || scope == t.catalog.Scopes[kind]["container"]
	case schema.GroupVersionKind{Version: "v1", Kind: "Node"}:
		return scope == nil
	default:
		return false
	}
}

func (c *Catalog) metricRelations(kind schema.GroupVersionKind, names []string) ([]metricRelation, error) {
	if len(names) == 0 {
		return nil, nil
	}
	parents := []schema.GroupVersionKind{kind}
	if v := c.Virtual[kind]; v != nil {
		parents = append(parents, v.Root)
	}
	graph := c.Graph(parents...)
	seen := make(map[string]bool)
	var relations []metricRelation
	for _, name := range names {
		if seen[name] {
			return nil, fmt.Errorf("duplicate relation %q", name)
		}
		seen[name] = true
		relation := metricRelation{name: name}
		for _, source := range parents {
			for _, step := range graph[source] {
				if step.Reverse {
					continue
				}
				edges := step.Edge.Variants
				if len(edges) == 0 {
					edges = []*orm.Association{step.Edge}
				}
				for _, edge := range edges {
					// A scoped binding on the backing object can include siblings.
					// Row-specific refs are declared on the virtual kind itself.
					if edge.ID == name && (source == kind || edge.Scope == nil) {
						relation.edges = append(relation.edges, edge)
					}
				}
			}
			if len(relation.edges) > 0 {
				break
			}
		}
		if len(relation.edges) == 0 {
			return nil, fmt.Errorf("unknown relation %q on %s", name, kind.GroupKind())
		}
		relations = append(relations, relation)
	}
	return relations, nil
}

// A render context belongs to one visible Kubernetes object. Columns and
// container rows referencing the same relation share its resolved objects.
type metricContext struct {
	now      time.Time
	object   *unstructured.Unstructured
	resource *unstructured.Unstructured
	row      map[string]any
	reader   *queryReader
	related  map[string][]map[string]any
	cells    []metricCell
}

func (m *metricContext) objects(ctx context.Context, rel metricRelation) ([]map[string]any, error) {
	if items, ok := m.related[rel.name]; ok {
		return items, nil
	}
	var found orm.ObjectMatches
	for _, edge := range rel.edges {
		source := m.object
		if edge.From.GroupKind() == m.resource.GroupVersionKind().GroupKind() {
			source = m.resource
		}
		// A polymorphic relation can point to an API group that is not installed.
		// Inspect the reference before asking the mapper for the candidate type.
		if edge.Via == "objectRef" {
			var resource schema.GroupResource
			if edge.AnyTarget {
				resource = m.reader.metrics.catalog.ResourceForKind(edge.To)
			}
			ref, err := edge.References(source, resource)
			if err != nil {
				return nil, err
			}
			if len(ref) == 0 {
				continue
			}
		}
		items, err := m.reader.Related(ctx, source, orm.Step{Edge: edge}, true)
		if err != nil {
			return nil, err
		}
		found.Add(items...)
	}
	sort.Slice(found.Items, func(i, j int) bool {
		a, b := found.Items[i], found.Items[j]
		if a.GetNamespace() != b.GetNamespace() {
			return a.GetNamespace() < b.GetNamespace()
		}
		if a.GetName() != b.GetName() {
			return a.GetName() < b.GetName()
		}
		return a.GroupVersionKind().String() < b.GroupVersionKind().String()
	})
	items := make([]map[string]any, 0, len(found.Items))
	for _, item := range found.Items {
		items = append(items, item.Object)
	}
	if m.related == nil {
		m.related = make(map[string][]map[string]any)
	}
	m.related[rel.name] = items
	return items, nil
}

func (m *metricContext) add(ctx context.Context, col treeColumn, row any, dest *displayCell) error {
	if m.reader != nil && m.reader.Local != nil && col.metric.template != nil {
		return fmt.Errorf("column %s (target %s) requires a live metrics provider and is unavailable with --offline", col.header, col.metric.target)
	}
	if m.reader == nil || m.reader.metrics == nil && m.reader.Local == nil {
		return fmt.Errorf("column %s needs a metric reader", col.header)
	}
	run := m.reader.metrics
	metric := col.metric
	cell := metricCell{dest: dest, format: col.format, header: col.header, now: m.now}
	if col.render != nil {
		cell.render, cell.context = col.render, renderContext{Resource: m.object.Object, Row: row}
	}
	*dest = missingCell(col.format)
	if metric.template == nil {
		var container string
		if metric.scope != nil || m.row != nil {
			container = orm.MemberName(row)
			if container == "" {
				return fmt.Errorf("column %s needs a container name", col.header)
			}
		}
		if m.reader.Local != nil {
			sample := m.reader.Local.Metric(m.resource)
			value, err := metrics.SampleValue(sample, container, metric.usage)
			if err != nil {
				return fmt.Errorf("column %s (target %s): %w", col.header, metric.target, err)
			}
			return cell.set(value)
		}
		cell.resource, cell.container, cell.usage = m.resource, container, metric.usage
		cell.key.target = metric.target
		m.cells = append(m.cells, cell)
		return nil
	}
	// Two concurrent watches can observe each other's reader Pods and Jobs.
	if run.catalog.targets[metric.target].Connection.Mode == "queryPod" && m.resource.GetLabels()[metrics.ReaderLabel] != "" {
		return cell.set("")
	}
	relations := make(map[string][]map[string]any, len(metric.relations))
	for _, rel := range metric.relations {
		items, err := m.objects(ctx, rel)
		if err != nil {
			return fmt.Errorf("column %s, relation %s: %w", col.header, rel.name, err)
		}
		relations[rel.name] = items
	}
	expr, err := metric.template.Render(m.resource.Object, row, relations)
	if err != nil {
		// Template execution errors can interpolate the input of an invalid range.
		if virtual := m.reader.VirtualRows[m.object]; col.group != nil || virtual != nil && virtual.Definition.Projection != nil {
			return fmt.Errorf("column %s: cannot render PromQL for the projected row", col.header)
		}
		return fmt.Errorf("column %s: %w", col.header, err)
	}
	if expr != "" {
		cell.key = metricKey{metric.target, expr}
		m.cells = append(m.cells, cell)
		return nil
	}
	return cell.set("")
}

type metricKey struct{ target, expr string }

type metricCell struct {
	now              time.Time
	render           *template.Template
	context          renderContext
	resource         *unstructured.Unstructured
	container, usage string
	key              metricKey
	dest             *displayCell
	format           *valueFormatter
	header           string
}

func (c metricCell) set(value string) error {
	if value == "" {
		*c.dest = missingCell(c.format)
	} else if c.format != nil {
		formatted, err := c.format.formatCellAt(value, c.now)
		if err != nil {
			return fmt.Errorf("cannot format metric for column %s: %w", c.header, err)
		}
		*c.dest = formatted
	} else {
		c.dest.value = orm.SingleLine(value)
	}
	c.context.Value = c.dest.value
	return c.context.apply(c.render, c.dest)
}

type metricRun struct {
	id      string
	catalog *Catalog
	kube    *rest.Config
	usage   *metrics.UsageReader
	at      time.Time
	cache   map[metricKey]string
}

func newMetricRun(c *Catalog, kube *rest.Config, client dynamic.Interface, mapper meta.RESTMapper) *metricRun {
	return &metricRun{id: string(uuid.NewUUID()), catalog: c, kube: kube, usage: metrics.NewUsageReader(client, mapper), at: time.Now(), cache: make(map[metricKey]string)}
}

func (r *metricRun) reset() {
	r.at = time.Now()
	clear(r.cache)
	r.usage.Reset()
}

// All cells in a snapshot evaluate at the same instant. Only the author of
// the PromQL determines which objects to aggregate into an expression.
func (r *metricRun) fill(ctx context.Context, cells []metricCell) error {
	if len(cells) == 0 {
		return nil
	}
	byTarget := make(map[string][]string)
	seen := make(map[metricKey]bool)
	var usage []*unstructured.Unstructured
	for _, cell := range cells {
		if cell.resource != nil {
			usage = append(usage, cell.resource)
			continue
		}
		k := cell.key
		if _, ok := r.cache[k]; !ok && !seen[k] {
			seen[k] = true
			byTarget[k.target] = append(byTarget[k.target], k.expr)
		}
	}
	if len(usage) > 0 {
		if err := r.usage.Prefetch(ctx, usage); err != nil {
			return fmt.Errorf("read usage metrics: %w", err)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(byTarget)) {
		exprs := byTarget[id]
		values, err := r.catalog.targets[id].Prometheus(ctx, r.kube, r.id, exprs, r.at)
		if err != nil {
			return fmt.Errorf("target %q: %w", id, err)
		}
		if len(exprs) != len(values) {
			return fmt.Errorf("target %q returned %d values for %d expressions", id, len(values), len(exprs))
		}
		for i, expr := range exprs {
			r.cache[metricKey{id, expr}] = values[i]
		}
	}
	for _, cell := range cells {
		value := r.cache[cell.key]
		if obj := cell.resource; obj != nil {
			var err error
			value, err = r.usage.Read(ctx, obj, cell.container, cell.usage)
			if err != nil {
				return fmt.Errorf("%s %s/%s: column %s (target %s): %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), cell.header, cell.key.target, err)
			}
		}
		if err := cell.set(value); err != nil {
			return err
		}
	}
	return nil
}
