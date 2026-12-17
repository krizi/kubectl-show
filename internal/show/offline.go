package show

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

func (o *Options) showFiles(ctx context.Context, catalog *Catalog, in io.Reader, w io.Writer, args []string) error {
	infos, namespace, err := o.localInputs(in, false, "")
	if err != nil {
		return err
	}
	snapshot, mapper, err := orm.IndexFiles(&catalog.Catalog, infos, namespace)
	if err != nil {
		return err
	}
	targets, err := fileTargets(snapshot, mapper, namespace, o.Query, args)
	if err != nil {
		return err
	}
	reader := newQueryReader(nil, nil, mapper, nil, orm.PageSize, namespace)
	reader.useCatalog(catalog)
	reader.Local = snapshot
	return o.display(ctx, w, reader, targets, namespace)
}

func (o *Options) localInputs(in io.Reader, recursive bool, policyPath string) ([]*resource.Info, string, error) {
	names := o.Filenames
	if policyPath != "" {
		var err error
		names, err = manifestPathsExcept(names, recursive, policyPath)
		if err != nil {
			return nil, "", err
		}
		if len(names) == 0 {
			return nil, "", nil
		}
	}
	builder := resource.NewLocalBuilder().Unstructured()
	if err := addFilenames(builder, in, names, false, true, recursive); err != nil {
		return nil, "", err
	}
	infos, err := builder.Flatten().RequireObject(false).Do().Infos()
	if err != nil {
		return nil, "", err
	}
	namespace := ""
	if !o.AllNamespaces && o.Config != nil && o.Config.Namespace != nil {
		namespace = *o.Config.Namespace
	}
	return infos, namespace, nil
}

// Exclude the explicitly supplied policy before Kubernetes decodes directory
// contents. Reuse kubectl's extension, directory and explicit-file semantics.
func manifestPathsExcept(names []string, recursive bool, policyPath string) ([]string, error) {
	policy, err := filepath.Abs(policyPath)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, name := range names {
		if name == "-" || strings.Contains(name, "://") {
			files = append(files, name)
			continue
		}
		roots := []string{name}
		if _, err := os.Stat(name); os.IsNotExist(err) {
			matches, err := filepath.Glob(name)
			if err != nil {
				return nil, err
			}
			if len(matches) > 0 {
				roots = matches
			}
		}
		for _, root := range roots {
			visitors, err := resource.ExpandPathsToFileVisitors(nil, root, recursive, resource.FileExtensions, nil)
			if err != nil {
				return nil, err
			}
			for _, visitor := range visitors {
				path := visitor.(*resource.FileVisitor).Path
				abs, err := filepath.Abs(path)
				if err != nil {
					return nil, err
				}
				if manifest.PathKey(abs) != manifest.PathKey(policy) {
					files = append(files, path)
				}
			}
		}
	}
	return files, nil
}

func fileTargets(s *orm.FileSnapshot, m *orm.FileMapper, ns, query string, args []string) ([]target, error) {
	var targets []target
	add := func(kind schema.GroupVersionKind, name string) error {
		mapping, err := m.RESTMapping(kind.GroupKind(), kind.Version)
		if err != nil {
			return err
		}
		scope := ns
		if mapping.Scope.Name() == meta.RESTScopeNameRoot {
			scope = ""
		}
		targets = append(targets, target{mapping, scope, name})
		return nil
	}
	if len(args) == 0 && query != "" {
		terms, err := parseQuery(query)
		if err != nil {
			return nil, err
		}
		args = []string{terms[0].name}
	}
	if len(args) == 0 {
		for _, kind := range s.Kinds {
			if err := add(kind, ""); err != nil {
				return nil, err
			}
		}
		return targets, nil
	}
	// Support the same kind/name, kind name ... and kind,kind selectors as live reads.
	if len(args) == 1 && !strings.Contains(args[0], "/") {
		args = resource.SplitResourceArgument(args[0])
	} else if len(args) > 1 && !strings.Contains(args[0], "/") {
		kind := args[0]
		names := args[1:]
		args = make([]string, 0, len(names))
		for _, name := range names {
			args = append(args, kind+"/"+name)
		}
	}
	for _, arg := range args {
		kind, err := m.Index.Resolve(arg)
		if err != nil {
			return nil, err
		}
		_, name, _ := strings.Cut(arg, "/")
		if err := add(kind, name); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

// A kind requested with --relations may be absent. Also walk declared file
// references that bypass those visible levels so their endpoints still appear.
func (p *queryPlan) fileShortcuts(g orm.Graph) *queryPlan {
	if len(p.Steps) < 2 {
		return nil
	}
	direct := newQueryPlan(p.Mapper, p.Kinds[0])
	for i := 0; i < len(p.Steps); {
		end := i + 1
		hop := p.Steps[i:end]
		for j := len(p.Steps); j > end; j-- {
			if !slices.Contains(p.Visible[i+1:j], true) {
				continue
			}
			folded := g.WithFileReferences(p.Kinds[i], p.Steps[i:j], p.Kinds[0])
			if len(folded) == 1 {
				hop, end = folded, j
				break
			}
		}
		direct.appendPath(len(direct.Kinds)-1, hop)
		direct.Visible[len(direct.Visible)-1] = p.Visible[end]
		i = end
	}
	if len(direct.Steps) == len(p.Steps) {
		return nil
	}
	direct.Mappings = p.Mappings
	return direct
}
