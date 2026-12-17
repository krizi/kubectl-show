package show

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/ormcheck"
	"github.com/krizi/kubectl-orm/internal/ormquery"
	"k8s.io/client-go/discovery"
)

// Validate association chains and compile saved views against an empty local
// snapshot, including their SQL expressions and nested view dependencies.
func (c *Catalog) validateORMCatalog() error {
	s := c.schemaSnapshot()
	if err := s.ValidatePaths(); err != nil {
		return err
	}
	for _, name := range c.QueryViewNames() {
		view := c.savedQueries[name]
		query, err := view.statement()
		if err != nil {
			return fmt.Errorf("View/%s: %w", name, err)
		}
		cols, err := s.queries().Columns(context.Background(), query)
		if err == nil {
			_, err = view.Terminal.bind(cols, c.units)
		}
		if err != nil {
			return fmt.Errorf("View/%s: %w", name, err)
		}
	}
	return nil
}

// Each command uses the effective catalog. Interactive commands reuse the live API
// client, but start each observation with fresh objects and relationship indexes.
type ormSession struct {
	options         *Options
	catalog         *Catalog
	in              io.Reader
	out, diagnostic io.Writer
	policy          string
	live            *ormSnapshot
}

func (o *Options) RunORM(ctx context.Context, bundled fs.FS, in io.Reader, out, diagnostic io.Writer, command, expr, policy string) error {
	if command == "check" && len(o.Filenames) == 0 {
		return fmt.Errorf("check requires -f FILE, DIRECTORY or -")
	}
	if (command == "watch" || command == "shell") && slices.Contains(o.Filenames, "-") {
		return fmt.Errorf("%s accepts manifest files and directories (stdin is unavailable for repeated queries)", command)
	}
	c, err := LoadCatalog(bundled, o.Settings)
	if err != nil {
		return err
	}
	if o.ORMDiscover {
		if o.Offline || len(o.Filenames) > 0 {
			return fmt.Errorf("--discover requires a live connection and cannot be combined with --offline or -f")
		}
		client, err := o.Config.ToDiscoveryClient()
		if err != nil {
			return err
		}
		if err = c.Discover(client); err != nil {
			if !discovery.IsGroupDiscoveryFailedError(err) {
				return err
			}
			fmt.Fprintf(diagnostic, "Warning: partial API discovery: %v\n", err)
		}
	}
	session := ormSession{options: o, catalog: c, in: in, out: out, diagnostic: diagnostic, policy: policy}
	switch command {
	case "shell":
		return session.shell(ctx)
	case "watch":
		return session.watch(ctx, expr)
	default:
		return session.execute(ctx, command, expr)
	}
}

// File indexing and discovery enrich these maps for one snapshot. A deleted
// manifest or CRD must disappear again on the next observation.
func (base *Catalog) forInput() *Catalog {
	c := *base
	c.Catalog = c.Catalog.ForInput()
	return &c
}

func (s *ormSession) snapshot(ctx context.Context) (*ormSnapshot, error) {
	if s.live != nil {
		s.live.Snapshot.Reset()
		return s.live, nil
	}
	snapshot, err := s.options.ormSnapshot(ctx, s.catalog, s.in, s.policy)
	if err == nil && snapshot.Local == nil {
		s.live = snapshot
		s.catalog = snapshot.catalog
	}
	return snapshot, err
}

func (s *ormSession) query(ctx context.Context, q ormquery.Query, out io.Writer) error {
	var layout *viewTerminal
	if name, ok := q.SavedView(); ok && !s.options.FlatQuery {
		view, err := s.catalog.findView(name)
		if err != nil {
			return err
		}
		if view.Terminal != nil {
			layout = view.Terminal
			q, err = view.statement()
			if err != nil {
				return err
			}
		}
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	return snapshot.queryRows(ctx, q, out, false, !s.options.FlatQuery, layout)
}

func (s *ormSession) execute(ctx context.Context, command, expr string) error {
	if command == "view-columns" || command == "view-describe" {
		return s.describeViews(ctx, expr, command == "view-describe")
	}
	if command == "view" {
		if expr == "" {
			for _, name := range s.catalog.QueryViewNames() {
				if _, err := fmt.Fprintln(s.out, name); err != nil {
					return err
				}
			}
			return nil
		}
		_, err := s.catalog.findView(expr)
		if err != nil {
			return err
		}
		return s.query(ctx, ormquery.FromView(viewName(expr)), s.out)
	}
	switch command {
	case "entities", "describe", "explain":
		schema, err := s.options.ormSchema(s.catalog.forInput(), s.in, s.policy)
		if err != nil {
			return err
		}
		switch command {
		case "entities":
			return schema.writeEntities(s.out)
		case "describe":
			return schema.describeEntity(s.out, expr)
		default:
			q, err := ormquery.Parse(expr)
			if err != nil {
				return err
			}
			return schema.queryRows(ctx, q, s.out, true, !s.options.FlatQuery, nil)
		}
	case "check":
		snapshot, err := s.snapshot(ctx)
		if err != nil {
			return err
		}
		return ormcheck.Run(ctx, snapshot.Snapshot, s.out)
	default:
		q, err := ormquery.Parse(expr)
		if err != nil {
			return err
		}
		return s.query(ctx, q, s.out)
	}
}

// QueryViewNames lists the runnable views in the effective catalog.
func (c *Catalog) QueryViewNames() []string {
	return slices.Sorted(maps.Keys(c.savedQueries))
}

type savedView struct {
	Query    string        `yaml:"query"`
	Terminal *viewTerminal `yaml:"terminal"`
}

func (v savedView) statement() (ormquery.Query, error) { return ormquery.Parse(v.Query) }

func viewName(name string) string { return strings.TrimPrefix(strings.ToLower(name), "views.") }

func (c *Catalog) findView(name string) (savedView, error) {
	if view, ok := c.savedQueries[viewName(name)]; ok {
		return view, nil
	}
	return savedView{}, fmt.Errorf("unknown query view %q (list saved queries with kubectl orm view, resource layouts with kubectl orm layouts)", name)
}

func (s *ormSession) describeViews(ctx context.Context, name string, includeQuery bool) error {
	names := s.catalog.QueryViewNames()
	if name != "" {
		names = []string{viewName(name)}
	}
	schema, err := s.options.ormSchema(s.catalog.forInput(), s.in, s.policy)
	if err != nil {
		return err
	}
	table := tabwriter.NewWriter(s.out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "VIEW\tCOLUMNS"); err != nil {
		return err
	}
	for _, name := range names {
		view, err := s.catalog.findView(name)
		if err != nil {
			return err
		}
		q, err := view.statement()
		if err != nil {
			return err
		}
		columns, err := schema.queries().Columns(ctx, q)
		if err != nil {
			return fmt.Errorf("View/%s: %w", name, err)
		}
		if _, err := fmt.Fprintf(table, "%s\t%s\n", name, strings.Join(columns, ", ")); err != nil {
			return err
		}
		if includeQuery {
			if _, err := fmt.Fprintln(table, "\n"+strings.TrimSpace(view.Query)); err != nil {
				return err
			}
		}
	}
	return table.Flush()
}

type ormSnapshot struct {
	*orm.Snapshot
	catalog *Catalog
}

func (c *Catalog) querySnapshot(s *orm.Snapshot) *ormSnapshot {
	viewCatalog := *c
	viewCatalog.Catalog = *s.Catalog
	return &ormSnapshot{Snapshot: s, catalog: &viewCatalog}
}

func (s *ormSnapshot) queries() *ormquery.Engine {
	return &ormquery.Engine{Snapshot: s.Snapshot, View: s.catalog.viewQuery}
}

func (c *Catalog) viewQuery(name string) (string, error) {
	view, err := c.findView(name)
	return view.Query, err
}

func (o *Options) ormSnapshot(ctx context.Context, c *Catalog, in io.Reader, policyPath string) (*ormSnapshot, error) {
	if !o.Offline && len(o.Filenames) == 0 {
		if policyPath != "" {
			return nil, errors.New("a check policy requires manifest input")
		}
		cfg, err := o.Config.ToRESTConfig()
		if err != nil {
			return nil, err
		}
		ns, _, err := o.Config.ToRawKubeConfigLoader().Namespace()
		if err != nil {
			return nil, err
		}
		if o.AllNamespaces {
			ns = ""
		}
		c = c.forInput()
		reader, err := liveReader(o.Config, c, cfg)
		if err != nil {
			return nil, err
		}
		reader.Namespace = ns
		return c.querySnapshot(orm.NewLiveSnapshot(&reader.Reader)), nil
	}
	if len(o.Filenames) == 0 {
		return nil, errors.New("offline queries and checks require -f FILE, DIRECTORY or -")
	}
	infos, ns, err := o.localInputs(in, true, policyPath)
	if err != nil {
		return nil, err
	}
	if len(infos) == 0 && !o.Watch {
		return nil, errors.New("no Kubernetes objects in manifest input")
	}
	snapshot, err := orm.NewLocalSnapshot(ctx, &c.Catalog, infos, ns, policyPath)
	if err != nil {
		return nil, err
	}
	return c.querySnapshot(snapshot), nil
}
