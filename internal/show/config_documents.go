package show

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ValidateConfig checks an explicit file or directory in the context of the
// active catalogs. With no input it returns the active configuration documents.
func ValidateConfig(bundled fs.FS, configPath, input string) ([]manifest.Document, error) {
	var selected []manifest.Document
	var profiles []pluginconfig.Config
	if input != "" {
		docs, err := manifest.ReadPath(input, nil)
		if err != nil {
			return nil, err
		}
		if len(docs) == 0 {
			return nil, fmt.Errorf("%s: no %s configuration manifests found", input, manifest.APIVersion)
		}
		selected = docs
		clients := make(map[string]string)
		for _, doc := range docs {
			if doc.Kind == manifest.ClientConfig {
				if previous, ok := clients[doc.ObjectID()]; ok {
					return nil, fmt.Errorf("duplicate %s in %s and %s", doc.ObjectID(), previous, doc.Location())
				}
				clients[doc.ObjectID()] = doc.Location()
				cfg, err := pluginconfig.FromDocument(doc)
				if err != nil {
					return nil, err
				}
				profiles = append(profiles, cfg)
			}
		}
	}
	if configPath != "" || len(profiles) == 0 {
		cfg, err := pluginconfig.Load(configPath)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, cfg)
	}
	for _, cfg := range profiles {
		dirs, err := cfg.CatalogDirectories()
		if err != nil {
			return nil, err
		}
		layers, err := readCatalogLayers(bundled, dirs, cfg, input)
		if err != nil {
			return nil, err
		}
		c, err := buildCatalog(layers, cfg)
		if err != nil {
			return nil, err
		}
		if err := c.validateORMCatalog(); err != nil {
			return nil, err
		}
		if err := c.validateDefaultViews(); err != nil {
			return nil, fmt.Errorf("default views in %s: %w", cfg.Path, err)
		}
		// A shared column can use a different relation or metric scope on each kind.
		type checkKey struct {
			location string
			kind     schema.GroupVersionKind
		}
		validated := make(map[checkKey]bool)
		checkView := func(kind schema.GroupVersionKind, doc manifest.Document) error {
			key := checkKey{doc.Location(), kind}
			if validated[key] {
				return nil
			}
			validated[key] = true
			return c.addView(c.tableForKind(kind), kind, doc)
		}
		for _, defs := range []definitionsByKind{c.kindViews, c.kindColumns} {
			for kind, files := range defs {
				for _, name := range files.names() {
					if err := checkView(kind, files[name]); err != nil {
						return nil, err
					}
				}
			}
		}
		for _, doc := range selected {
			if doc.Kind != manifest.View && doc.Kind != manifest.Column {
				continue
			}
			_, kinds, err := keyFor(doc)
			if err != nil {
				return nil, err
			}
			for _, kind := range kinds {
				if err := checkView(kind, doc); err != nil {
					return nil, err
				}
			}
		}
		if input == "" {
			active, err := c.effectiveDocuments(layers)
			if err != nil {
				return nil, err
			}
			if cfg.Document != nil {
				selected = append(selected, *cfg.Document)
			}
			selected = append(selected, active...)
		}
	}
	for _, doc := range selected {
		if err := doc.Validate(); err != nil {
			return nil, err
		}
	}
	return selected, nil
}

func (c *Catalog) validateDefaultViews() error {
	checked := make(map[string]bool)
	check := func(key string, names []string, files viewSet) error {
		for _, name := range names {
			if _, ok := files[name]; !ok {
				return fmt.Errorf("%s: unknown table layout %q (available: %s)", key, name, strings.Join(files.names(), ", "))
			}
		}
		return nil
	}
	known := make(map[schema.GroupVersionKind]bool)
	for kind := range c.Resources {
		known[kind] = true
	}
	for kind := range c.kindViews {
		if !kind.Empty() {
			known[kind] = true
		}
	}
	for kind := range c.kindColumns {
		if !kind.Empty() {
			known[kind] = true
		}
	}
	kinds := slices.Collect(maps.Keys(known))
	slices.SortFunc(kinds, func(a, b schema.GroupVersionKind) int { return strings.Compare(a.String(), b.String()) })
	for _, kind := range kinds {
		key := orm.ApiGroupName(kind.Group) + "/" + strings.ToLower(kind.Kind)
		checked[key] = true
		if err := check(key+" ("+kind.Version+")", c.defaultViews.ForKind(kind.GroupKind()), c.effectiveViews(kind)); err != nil {
			return err
		}
	}
	// A resource supplied only by live discovery can still use global views.
	for _, key := range slices.Sorted(maps.Keys(c.defaultViews.ByResource)) {
		if !checked[key] {
			if err := check(key, c.defaultViews.ByResource[key], c.effectiveViews(schema.GroupVersionKind{})); err != nil {
				return err
			}
		}
	}
	return nil
}
