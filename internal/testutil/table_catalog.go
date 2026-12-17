package testutil

import (
	_ "embed"
	"io/fs"
	"testing/fstest"
)

//go:embed testdata/table-layouts.fixture
var tableLayouts []byte

// TableCatalog adds user-defined table layouts to the production resources for
// tests of the tree printer. The CLI and catalog inventory tests use the bundle directly.
func TableCatalog(bundle fs.FS) fs.FS {
	files := fstest.MapFS{"test-layouts.yaml": &fstest.MapFile{Data: tableLayouts}}
	copyFile := func(path string) error {
		data, err := fs.ReadFile(bundle, path)
		if err == nil {
			files[path] = &fstest.MapFile{Data: data}
		}
		return err
	}
	for _, root := range []string{"resource", "unit", "target"} {
		err := fs.WalkDir(bundle, root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			return copyFile(path)
		})
		if err != nil {
			panic(err)
		}
	}
	if err := copyFile("config.example.yaml"); err != nil {
		panic(err)
	}
	return files
}
