package show

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/metrics"
	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type catalogLayer = []manifest.Document

// The logical identity is independent of the Kubernetes name of a View or Resource.
type catalogKey struct {
	kind     string
	resource orm.KindSpec
	name     string
}

type displayMatch struct {
	slot    catalogKey
	targets int
}

func (key catalogKey) match(kind schema.GroupVersionKind, targets int) displayMatch {
	key.resource = orm.KindSpec{APIVersion: kind.GroupVersion().String(), Kind: kind.Kind}
	return displayMatch{key, targets}
}

func keyFor(doc manifest.Document) (catalogKey, []schema.GroupVersionKind, error) {
	key := catalogKey{kind: doc.Kind, name: doc.Name}
	switch doc.Kind {
	case manifest.Resource:
		source, _, err := orm.ResourceHeader(doc)
		if err != nil {
			return key, nil, err
		}
		key.name, key.resource = "", source
	case manifest.View, manifest.Column:
		var v displayIdentity
		if err := json.Unmarshal(doc.Spec, &v); err != nil {
			return key, nil, err
		}
		if doc.Kind == manifest.View {
			var saved struct{ Query *string }
			if err := json.Unmarshal(doc.Spec, &saved); err != nil {
				return key, nil, err
			}
			if saved.Query != nil {
				return key, nil, nil
			}
		}
		key.name = v.Name
		kinds, err := v.kinds()
		return key, kinds, err
	}
	return key, nil, nil
}

func (id displayIdentity) kinds() ([]schema.GroupVersionKind, error) {
	refs := id.ResourceRefs
	field := "spec.resourceRefs"
	if id.ResourceRef != nil {
		if refs != nil {
			return nil, errors.New("choose one of spec.resourceRef and spec.resourceRefs")
		}
		refs, field = []orm.KindSpec{*id.ResourceRef}, "spec.resourceRef"
	}
	if len(refs) == 0 {
		return nil, errors.New("set spec.resourceRef or a nonempty spec.resourceRefs")
	}
	seen := make(map[schema.GroupVersionKind]bool)
	var kinds []schema.GroupVersionKind
	for _, ref := range refs {
		kind, err := ref.DisplayKind()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		if seen[kind] || kind.Empty() && len(refs) > 1 {
			return nil, fmt.Errorf("duplicate or overlapping %s entry %v", field, ref)
		}
		seen[kind] = true
		kinds = append(kinds, kind)
	}
	return kinds, nil
}

type definitionOrigin struct {
	key      catalogKey
	location string
}

type catalogOverlay struct {
	owners         map[string]definitionOrigin
	latestDisplays map[string]string
	matchSizes     map[catalogKey]int
}

func loadCatalog(bundled fs.FS, dirs []pluginconfig.CatalogDirectory, settings pluginconfig.Config) (*Catalog, error) {
	layers, err := readCatalogLayers(bundled, dirs, settings, "")
	if err != nil {
		return nil, err
	}
	return buildCatalog(layers, settings)
}

// A nested configured path is its own layer. Its manifests must not also be
// collected as duplicates in an enclosing search root.
func readCatalogLayers(bundled fs.FS, dirs []pluginconfig.CatalogDirectory, settings pluginconfig.Config, extra string) ([]catalogLayer, error) {
	docs, err := manifest.ReadFS(bundled, ".", "", nil)
	if err != nil {
		return nil, fmt.Errorf("bundled catalog: %w", err)
	}
	layers := []catalogLayer{docs}
	dirs = slices.Clone(dirs)
	var catalogRoots []string
	for _, dir := range dirs {
		catalogRoots = append(catalogRoots, dir.Path)
	}
	// An explicitly selected profile may share its file with catalog objects.
	if doc := settings.Document; doc != nil {
		root := manifest.CatalogRoot(doc.Path, catalogRoots, "")
		ext := strings.ToLower(filepath.Ext(doc.Path))
		if root == "" || (ext != ".yaml" && ext != ".yml") {
			dirs = append(dirs, pluginconfig.CatalogDirectory{Path: doc.Path, Source: "ClientConfig file"})
		}
	}
	if extra != "" {
		dirs = append(dirs, pluginconfig.CatalogDirectory{Path: extra, Source: "validation input"})
	}
	roots := make(map[string]bool)
	last := make(map[string]int)
	for i := range dirs {
		path, err := filepath.Abs(dirs[i].Path)
		if err != nil {
			return nil, err
		}
		dirs[i].Path = path
		key := manifest.PathKey(path)
		roots[key], last[key] = true, i
	}
	for i, dir := range dirs {
		if last[manifest.PathKey(dir.Path)] != i {
			continue
		}
		if dir.Source == pluginconfig.ConfiguredCatalog {
			if err := dir.Check(); err != nil {
				return nil, fmt.Errorf("catalog.paths in %s: %w", settings.Path, err)
			}
		}
		docs, err := manifest.ReadPath(dir.Path, roots)
		if err != nil {
			if (dir.Source == pluginconfig.UserCatalog || dir.Source == pluginconfig.EnvironmentCatalog) && errors.Is(err, os.ErrNotExist) {
				if _, statErr := os.Stat(dir.Path); errors.Is(statErr, os.ErrNotExist) {
					continue
				}
			}
			return nil, fmt.Errorf("load catalog from %s: %w", dir.Path, err)
		}
		for j := range docs {
			docs[j].Root = manifest.CatalogRoot(docs[j].Path, catalogRoots, docs[j].Root)
			if settings.Document != nil && manifest.PathKey(docs[j].Path) == manifest.PathKey(settings.Path) {
				docs[j].Root = settings.Document.Root
			}
		}
		layers = append(layers, docs)
	}
	return layers, nil
}

func buildCatalog(layers []catalogLayer, settings pluginconfig.Config) (*Catalog, error) {
	mapping, definitions, err := orm.CompileMappings(layers)
	if err != nil {
		return nil, err
	}
	c := &Catalog{
		Catalog: *mapping, defaultViews: settings.Views, kindViews: make(definitionsByKind),
		kindColumns: make(definitionsByKind), targets: make(map[string]*metrics.Target),
	}
	c.units.colors = settings.EffectiveColors()
	c.units.timeSettings = settings.Time
	overlay := catalogOverlay{
		owners:         make(map[string]definitionOrigin),
		latestDisplays: make(map[string]string),
		matchSizes:     make(map[catalogKey]int),
	}
	// Replacing a manifest by Kubernetes object identity also replaces its target list.
	for _, layer := range layers {
		for _, doc := range layer {
			if doc.Kind == manifest.Column || doc.Kind == manifest.View {
				overlay.latestDisplays[doc.ObjectID()] = doc.Location()
			}
		}
	}
	for i, layer := range layers {
		if err := c.addLayer(layer, overlay, definitions[i]); err != nil {
			return nil, err
		}
	}
	c.units.ranges = settings.Units
	if err := c.units.validate(); err != nil {
		if settings.Path != "" && errors.Is(err, ErrInvalidUnitRanges) {
			return nil, fmt.Errorf("plugin config %s: %w", settings.Path, err)
		}
		return nil, fmt.Errorf("unit definitions: %w", err)
	}
	for kind := range c.kindViews {
		c.IncludeKind(kind)
	}
	for kind := range c.kindColumns {
		c.IncludeKind(kind)
	}
	return c, nil
}

// Names in references are logical catalog identities. Kubernetes object names
// additionally identify the individual manifests when applied to a cluster.
func (c *Catalog) addLayer(layer catalogLayer, overlay catalogOverlay, definitions []orm.ResourceSpec) error {
	objects := make(map[string]string)
	displayNames := make(map[displayMatch]string)
	queryViews := make(map[string]string)
	for i, doc := range layer {
		if doc.Kind == manifest.ClientConfig {
			continue
		}
		id, kinds, err := keyFor(doc)
		if err != nil {
			return fmt.Errorf("%s: %w", doc.Location(), err)
		}
		key := doc.ObjectID()
		if previous, exists := overlay.owners[key]; exists && previous.key != id {
			return fmt.Errorf("%s and %s give %s two different catalog identities", previous.location, doc.Location(), key)
		}
		overlay.owners[key] = definitionOrigin{id, doc.Location()}
		// Units and targets are referenced by a catalog-wide name.
		if doc.Kind == manifest.Unit || doc.Kind == manifest.Target {
			key = doc.Kind + "/" + doc.Name
		}
		if previous, ok := objects[key]; ok {
			return fmt.Errorf("duplicate %s in both %s and %s", key, previous, doc.Location())
		}
		objects[key] = doc.Location()
		switch doc.Kind {
		case manifest.Resource:
			def := definitions[i]
			if def.Render != "" {
				kind, err := def.Resource.GVK()
				if err != nil {
					return err
				}
				if err := c.addResourceRender(kind, def.Render, doc.Location()); err != nil {
					return err
				}
			}
		case manifest.View, manifest.Column:
			if doc.Kind == manifest.View && len(kinds) == 0 {
				if old := queryViews[doc.Name]; old != "" {
					return fmt.Errorf("%s and %s both define query view %q", old, doc.Location(), doc.Name)
				}
				queryViews[doc.Name] = doc.Location()
				var saved savedView
				if err := doc.DecodeSpec(&saved); err != nil {
					return err
				}
				if _, err := saved.statement(); err != nil {
					return fmt.Errorf("%s: %w", doc.Location(), err)
				}
				if err := saved.Terminal.compile(); err != nil {
					return fmt.Errorf("%s: %w", doc.Location(), err)
				}
				if err := doc.Validate(); err != nil {
					return err
				}
				if c.savedQueries == nil {
					c.savedQueries = make(map[string]savedView)
				}
				c.savedQueries[doc.Name] = saved
				continue
			}
			label := strings.ToLower(doc.Kind)
			if id.name == "" || strings.TrimSpace(id.name) != id.name || strings.ContainsAny(id.name, "/,") {
				return fmt.Errorf("%s: invalid spec.name %q; expected an unqualified %s name", doc.Location(), id.name, label)
			}
			files := c.kindViews
			if doc.Kind == manifest.Column {
				files = c.kindColumns
			} else {
				var preset struct {
					RelationPaths [][]string `json:"relationPaths"`
				}
				if err := json.Unmarshal(doc.Spec, &preset); err != nil {
					return fmt.Errorf("%s: %w", doc.Location(), err)
				}
				if len(preset.RelationPaths) > 0 {
					if c.viewPaths == nil {
						c.viewPaths = make(map[string][][]string)
					}
					c.viewPaths[doc.Location()] = preset.RelationPaths
				}
			}
			for _, kind := range kinds {
				match := id.match(kind, len(kinds))
				if previous, ok := displayNames[match]; ok {
					return fmt.Errorf("both %s and %s define %s %q with equal specificity for %v", previous, doc.Location(), label, id.name, kind)
				}
				displayNames[match] = doc.Location()
				if overlay.latestDisplays[key] != doc.Location() {
					continue
				}
				// The wildcard has its own slot. Among explicit matches, the shortest list wins.
				if size := overlay.matchSizes[match.slot]; size > 0 && size < match.targets {
					continue
				}
				overlay.matchSizes[match.slot] = match.targets
				if files[kind] == nil {
					files[kind] = make(viewSet)
				}
				files[kind][id.name] = doc
			}
			// Compile on selection or when config validate checks the whole catalog.
			continue
		case manifest.Unit:
			var spec unitFamilySpec
			if err := doc.DecodeSpec(&spec); err != nil {
				return err
			}
			registry, err := c.units.withFamily(doc.Name, spec)
			if err != nil {
				return fmt.Errorf("%s: %w: %w", doc.Location(), ErrInvalidUnitRanges, err)
			}
			c.units = registry
		case manifest.Target:
			var target metrics.Target
			if err := doc.DecodeSpec(&target); err != nil {
				return err
			}
			if err := target.Validate(doc.Root); err != nil {
				return fmt.Errorf("%s: %w", doc.Location(), err)
			}
			c.targets[doc.Name] = &target
		}
		if err := doc.Validate(); err != nil {
			return err
		}
	}
	return nil
}
