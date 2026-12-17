package pluginconfig

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	UserCatalog        = "user directory"
	ConfiguredCatalog  = "catalog.paths"
	EnvironmentCatalog = "KUBECTL_ORM_VIEWS_DIR"
)

type CatalogDirectory struct {
	Source string
	Path   string
}

// CatalogDirectories lists local search roots in the order they overlay the bundled catalog.
func (c Config) CatalogDirectories() ([]CatalogDirectory, error) {
	var dirs []CatalogDirectory
	if dir := os.Getenv(EnvironmentCatalog); dir != "" {
		dirs = append(dirs, CatalogDirectory{Source: EnvironmentCatalog, Path: dir})
	} else {
		if dir := UserDir(); dir != "" {
			dirs = append(dirs, CatalogDirectory{Source: UserCatalog, Path: dir})
		}
		for _, dir := range c.Catalog.Paths {
			dirs = append(dirs, CatalogDirectory{Source: ConfiguredCatalog, Path: dir})
		}
	}
	for i, dir := range dirs {
		absolute, err := filepath.Abs(dir.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: resolve %q: %w", dir.Source, dir.Path, err)
		}
		dirs[i].Path = absolute
	}
	return dirs, nil
}

func (d CatalogDirectory) Check() error {
	info, err := os.Stat(d.Path)
	if err == nil && !info.IsDir() {
		return fmt.Errorf("%s is not a directory", d.Path)
	}
	return err
}
