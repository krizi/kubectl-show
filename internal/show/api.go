package show

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/krizi/kubectl-orm/internal/orm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
)

type target struct {
	mapping         *meta.RESTMapping
	namespace, name string
}

func (o *Options) show(ctx context.Context, bundled fs.FS, in io.Reader, w io.Writer, args []string) error {
	catalog, err := LoadCatalog(bundled, o.Settings)
	if err != nil {
		return err
	}
	if o.Offline {
		return o.showFiles(ctx, catalog, in, w, args)
	}
	cfg, err := o.Config.ToRESTConfig()
	if err != nil {
		return err
	}
	ns, enforce, err := o.Config.ToRawKubeConfigLoader().Namespace()
	if err != nil {
		return err
	}
	targets, err := o.targets(in, args, ns, enforce)
	if err != nil {
		return err
	}
	if o.Watch && len(targets) != 1 {
		return errors.New("watch requires one named resource or one resource collection")
	}
	reader, err := liveReader(o.Config, catalog, cfg)
	if err != nil {
		return err
	}
	return o.display(ctx, w, reader, targets, ns)
}

func liveReader(config *genericclioptions.ConfigFlags, catalog *Catalog, cfg *rest.Config) (*queryReader, error) {
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	mapper, err := config.ToRESTMapper()
	if err != nil {
		return nil, err
	}
	metaClient, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	reader := newQueryReader(client, metaClient, mapper, nil, orm.PageSize, "")
	reader.useCatalog(catalog)
	reader.metrics = newMetricRun(catalog, cfg, client, mapper)
	// Use the same cluster-scoped discovery cache as the REST mapper for view
	// qualifiers, virtual parents and relations, including ordinary tables.
	discoveryClient, err := config.ToDiscoveryClient()
	if err != nil {
		return nil, err
	}
	if err := catalog.Discover(discoveryClient); err != nil && !discovery.IsGroupDiscoveryFailedError(err) {
		// Keep client-go's working in-cluster and localhost configurations.
		// Explain its implicit localhost fallback only after discovery fails.
		if cfg.Host == "http://localhost:8080" && os.Getenv("KUBERNETES_MASTER") == "" &&
			(config.Context == nil || *config.Context == "") && (config.APIServer == nil || *config.APIServer == "") {
			raw, loadErr := config.ToRawKubeConfigLoader().RawConfig()
			if loadErr == nil && raw.CurrentContext == "" {
				return nil, fmt.Errorf("no current Kubernetes context. Use --kubeconfig FILE or --context NAME for live reads, or -f FILE for manifest input (%w)", err)
			}
		}
		return nil, err
	}
	return reader, nil
}

func (o *Options) display(ctx context.Context, w io.Writer, reader *queryReader, targets []target, defaultNS string) error {
	if o.Query != "" || len(o.Relations) > 0 || o.AllRelations {
		return o.showQuery(ctx, w, reader, targets, defaultNS)
	}
	out := &tableOutput{out: w, catalog: reader.catalog, names: displaySelections(o.Views, o.Columns), options: o.tableOptions(w), reader: reader, hideRelationNames: o.RelationNamesSet && !o.ShowRelationNames}
	// Keep kinds together even when the command or manifest interleaves them.
	groups := make(map[schema.GroupVersionKind][]target)
	var order []schema.GroupVersionKind
	for _, t := range targets {
		kind := t.mapping.GroupVersionKind
		if _, exists := groups[kind]; !exists {
			order = append(order, kind)
			reader.Mappings[kind] = t.mapping
		}
		groups[kind] = append(groups[kind], t)
	}
	out.options.showKind = out.options.showKind || len(order) > 1
	hasTree := false
	for _, kind := range order {
		view, err := out.view(kind, groups[kind][0].mapping.Resource.GroupResource())
		if err != nil {
			return err
		}
		hasTree = hasTree || view.tree != nil
	}
	if o.ShowRelationNames && !hasTree {
		return errors.New("--show-relation-names requires --relations, --query, --all-relations or a view with relationPaths")
	}
	for _, kind := range order {
		err := o.showGroup(ctx, groups[kind], out)
		if flushErr := out.flush(ctx); flushErr != nil {
			return flushErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// The resource builder resolves aliases and file identities. The dynamic client fetches their live values.
func (o *Options) targets(in io.Reader, args []string, ns string, enforce bool) ([]target, error) {
	builder := resource.NewBuilder(o.Config).Unstructured().NamespaceParam(ns).DefaultNamespace().AllNamespaces(o.AllNamespaces)
	named, err := resource.HasNames(args)
	if err != nil {
		return nil, err
	}
	fromFiles := len(o.Filenames) != 0
	var targets []target
	if !fromFiles && !named && len(args) == 1 {
		for _, key := range resource.SplitResourceArgument(builder.ReplaceAliases(args[0])) {
			mapping, err := resource.NewBuilder(o.Config).Unstructured().ResourceTypes(key).SelectAllParam(true).Do().ResourceMapping()
			if err != nil {
				return nil, err
			}
			namespace := ns
			if o.AllNamespaces || mapping.Scope.Name() != meta.RESTScopeNameNamespace {
				namespace = ""
			}
			targets = append(targets, target{mapping, namespace, ""})
		}
		return targets, nil
	}
	if named && (o.Selector != "" || o.FieldSelector != "") {
		return nil, errors.New("choose named resources or a selector")
	}
	if err := addFilenames(builder, in, o.Filenames, enforce, false, false); err != nil {
		return nil, err
	}
	result := builder.ResourceTypeOrNameArgs(false, args...).Flatten().RequireObject(false).Do()
	err = result.Visit(func(info *resource.Info, err error) error {
		if err != nil {
			return err
		}
		if info.Name == "" {
			return fmt.Errorf("resource in %s needs metadata.name", info.Source)
		}
		if info.Namespaced() && info.Namespace == "" {
			return errors.New("retrieving a named resource requires a namespace")
		}
		targets = append(targets, target{info.Mapping, info.Namespace, info.Name})
		return nil
	})
	return targets, err
}

func addFilenames(builder *resource.Builder, in io.Reader, names []string, enforce, local, recursive bool) error {
	if enforce {
		builder.RequireNamespace()
	}
	stdin := false
	for _, name := range names {
		switch {
		case name == "-":
			if stdin {
				return errors.New("stdin can only be used once")
			}
			stdin = true
			builder.Stream(in, "STDIN").StdinInUse()
		case local && strings.Contains(name, "://"):
			return fmt.Errorf("--offline requires local files, got URL %q", name)
		default:
			builder.FilenameParam(false, &resource.FilenameOptions{Filenames: []string{name}, Recursive: recursive})
		}
	}
	return nil
}

func (o *Options) showGroup(ctx context.Context, targets []target, out *tableOutput) error {
	var sorted []*unstructured.Unstructured
	initialEvent := ""
	if o.Watch {
		initialEvent = string(watch.Added)
	}
	mapping := targets[0].mapping
	view, err := out.view(mapping.GroupVersionKind, mapping.Resource.GroupResource())
	if err != nil {
		return err
	}
	full := view.needsObject() || (o.SortBy != "" && !orm.MetadataField(o.SortBy))
	fullForNamed, err := o.namedFieldsNeedObject(full)
	if err != nil {
		return err
	}
	for _, t := range targets {
		needObject := full || t.name != "" && fullForNamed
		rv, err := o.readTarget(ctx, out.reader, t, needObject, func(obj *unstructured.Unstructured) error {
			if o.SortBy != "" {
				sorted = append(sorted, obj)
				return nil
			}
			return out.add(ctx, view, obj, initialEvent)
		})
		if err != nil {
			return err
		}
		if o.Watch {
			if err := out.flush(ctx); err != nil {
				return err
			}
			return o.watchTarget(ctx, t, rv, out, needObject)
		}
	}
	if o.SortBy == "" {
		return nil
	}
	if err := sortObjects(sorted, o.SortBy); err != nil {
		return err
	}
	for _, obj := range sorted {
		if err := out.add(ctx, view, obj, ""); err != nil {
			return err
		}
	}
	return nil
}

func (o *Options) readTarget(ctx context.Context, reader *queryReader, t target, full bool, emit func(*unstructured.Unstructured) error) (string, error) {
	if t.name != "" {
		return o.visitNamed(ctx, reader, t, full, emit)
	}
	opts := metav1.ListOptions{LabelSelector: o.Selector, FieldSelector: o.FieldSelector, Limit: orm.PageSize}
	return reader.VisitList(ctx, t.mapping, t.namespace, full, opts, emit)
}

func (o *Options) visitNamed(ctx context.Context, reader *queryReader, t target, full bool, emit func(*unstructured.Unstructured) error) (string, error) {
	kind := t.mapping.GroupVersionKind
	var objects []*unstructured.Unstructured
	// A file set can contain this name in several namespaces or under several virtual parents.
	if reader.Local != nil && (reader.catalog.Virtual[kind] != nil || t.namespace == "" && t.mapping.Scope.Name() == meta.RESTScopeNameNamespace) {
		opts := metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", t.name).String()}
		items, err := reader.Selected(ctx, kind, t.namespace, full, opts)
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			return "", fmt.Errorf("in supplied files: %w", apierrors.NewNotFound(t.mapping.Resource.GroupResource(), t.name))
		}
		objects = items
	} else {
		obj, err := reader.Get(ctx, kind, t.namespace, t.name, full)
		if err != nil {
			return "", err
		}
		objects = []*unstructured.Unstructured{obj}
	}
	var rv string
	for _, obj := range objects {
		rv = obj.GetResourceVersion()
		matched, err := o.matchNamed(obj)
		if err != nil {
			return "", err
		}
		if matched {
			if err := emit(obj); err != nil {
				return "", err
			}
		}
	}
	return rv, nil
}

func (o *Options) namedFieldsNeedObject(full bool) (bool, error) {
	selector, err := fields.ParseSelector(o.FieldSelector)
	if err != nil {
		return false, err
	}
	for _, req := range selector.Requirements() {
		full = full || !orm.MetadataField(req.Field)
	}
	return full, nil
}

func (o *Options) matchNamed(obj *unstructured.Unstructured) (bool, error) {
	if o.Selector == "" && o.FieldSelector == "" {
		return true, nil
	}
	labelsWanted, err := labels.Parse(o.Selector)
	if err != nil {
		return false, err
	}
	fieldsWanted, err := fields.ParseSelector(o.FieldSelector)
	if err != nil {
		return false, err
	}
	return labelsWanted.Matches(labels.Set(obj.GetLabels())) && orm.MatchesFields(obj, fieldsWanted), nil
}

func (o *Options) watchTarget(ctx context.Context, t target, rv string, out *tableOutput, full bool) error {
	opts := metav1.ListOptions{LabelSelector: o.Selector, FieldSelector: o.FieldSelector, ResourceVersion: rv}
	if t.name != "" {
		name := fields.OneTermEqualSelector("metadata.name", t.name).String()
		if opts.FieldSelector == "" {
			opts.FieldSelector = name
		} else {
			opts.FieldSelector += "," + name
		}
	}
	client := out.reader.Client
	if !full {
		// An aggregated API may return ordinary JSON events when it does not
		// serve PartialObjectMetadata. The dynamic decoder accepts both forms.
		config, err := o.Config.ToRESTConfig()
		if err != nil {
			return err
		}
		config = dynamic.ConfigFor(config)
		config.AcceptContentTypes = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1,application/json"
		restClient, err := rest.UnversionedRESTClientFor(config)
		if err != nil {
			return err
		}
		client = dynamic.New(restClient)
	}
	stream, err := client.Resource(t.mapping.Resource).Namespace(t.namespace).Watch(ctx, opts)
	if err != nil {
		return err
	}
	defer stream.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-stream.ResultChan():
			if !ok {
				if err := ctx.Err(); err != nil {
					return err
				}
				return fmt.Errorf("watch for %s closed by the API server: %w", t.mapping.Resource.Resource, io.ErrUnexpectedEOF)
			}
			if event.Type == watch.Error {
				return apierrors.FromObject(event.Object)
			}
			if event.Type == watch.Bookmark {
				continue
			}
			obj, ok := event.Object.(*unstructured.Unstructured)
			if !ok {
				return fmt.Errorf("unexpected watch object %T", event.Object)
			}
			if err := orm.FailedStatus(obj); err != nil {
				return err
			}
			obj.SetGroupVersionKind(t.mapping.GroupVersionKind)
			out.reader.reset()
			if err := out.object(ctx, obj, t.mapping.Resource.GroupResource(), string(event.Type)); err != nil {
				return err
			}
			if err := out.flush(ctx); err != nil {
				return err
			}
		}
	}
}

func describeAPIError(err error) error {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		s := status.Status()
		return fmt.Errorf("Kubernetes API %d %s: %w", s.Code, s.Reason, err)
	}
	return err
}
