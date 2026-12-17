// Package manifest reads the plugin's Kubernetes configuration objects.
package manifest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/krizi/kubectl-orm/crd"
	yamlv3 "gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
	strictjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"
)

const (
	Group        = "kubectl-orm.krizi.github.io"
	APIVersion   = Group + "/v1alpha1"
	ClientConfig = "ClientConfig"
	Resource     = "Resource"
	View         = "View"
	Column       = "Column"
	Unit         = "Unit"
	Target       = "Target"
)

// Document retains the original wire data for validation and export. Root is
// the catalog search root for relative host paths, regardless of nesting.
type Document struct {
	Path, Root            string
	Number                int
	Kind, Name, Namespace string
	Spec, JSON            json.RawMessage
}

func (d Document) ObjectID() string {
	// The Kubernetes client uses the default namespace when one is omitted.
	ns := d.Namespace
	if ns == "" {
		ns = "default"
	}
	return d.Kind + "/" + ns + "/" + d.Name
}

func (d Document) Location() string {
	if d.Number <= 1 {
		return d.Path
	}
	return fmt.Sprintf("%s (document %d)", d.Path, d.Number)
}

func (d Document) Validate() error {
	if err := crd.Validate(d.Kind, d.JSON); err != nil {
		return fmt.Errorf("%s: %w", d.Location(), err)
	}
	return nil
}

func (d Document) DecodeSpec(dst any) error {
	dec := yamlv3.NewDecoder(bytes.NewReader(d.Spec))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%s: %w", d.Location(), err)
	}
	return nil
}

// PathKey normalizes an absolute path for catalog-layer comparisons.
func PathKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// CatalogRoot returns the innermost search root containing path.
func CatalogRoot(path string, roots []string, fallback string) string {
	best := ""
	for _, root := range roots {
		if root == "" {
			continue
		}
		absolute, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(absolute, path)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) && len(absolute) > len(best) {
			best = absolute
		}
	}
	if best != "" {
		return best
	}
	return fallback
}

// ReadPath accepts an individual file (including a multi-document stream) or a
// directory. Excluded paths belong to other catalog layers and are read there.
func ReadPath(path string, exclude map[string]bool) ([]Document, error) {
	return readPath(path, exclude, "")
}

// ReadClientConfigs bootstraps the client before its active catalog paths are known.
func ReadClientConfigs(path string) ([]Document, error) {
	return readPath(path, nil, ClientConfig)
}

func readPath(path string, exclude map[string]bool, kind string) ([]Document, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return readFS(os.DirFS(abs), ".", abs, exclude, kind)
	}
	root := filepath.Dir(abs)
	return readFS(os.DirFS(root), filepath.Base(abs), root, exclude, kind)
}

func ReadFS(fsys fs.FS, entry, root string, exclude map[string]bool) ([]Document, error) {
	return readFS(fsys, entry, root, exclude, "")
}

func readFS(fsys fs.FS, entry, root string, exclude map[string]bool, kind string) ([]Document, error) {
	var docs []Document
	err := fs.WalkDir(fsys, entry, func(path string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		file := path
		if root != "" {
			file = filepath.Join(root, filepath.FromSlash(path))
		}
		if path != entry && (exclude[PathKey(file)] || item.IsDir() && item.Name() == ".git") {
			if item.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if item.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if path != entry && ext != ".yaml" && ext != ".yml" {
			return nil
		}
		if item.Type()&fs.ModeSymlink != 0 {
			info, err := fs.Stat(fsys, path)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
		} else if !item.Type().IsRegular() {
			return nil
		}
		f, err := fsys.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		rd := kyaml.NewYAMLReader(bufio.NewReader(f))
		for n := 1; ; n++ {
			data, err := rd.Read()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
			doc := Document{Path: file, Root: root, Number: n}
			ok, err := doc.parse(data, kind, path != entry && kind != "")
			if err != nil {
				return fmt.Errorf("%s: %w", doc.Location(), err)
			}
			if ok {
				docs = append(docs, doc)
			}
		}
	})
	return docs, err
}

// For malformed YAML during profile discovery, a readable top-level kind still
// identifies unrelated files. Keep diagnostics for possible profiles and explicit input.
func couldDeclareKind(data []byte, kind string) bool {
	found := false
	for line := range bytes.Lines(data) {
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || !bytes.Contains(line, []byte("kind")) {
			continue
		}
		var head metav1.TypeMeta
		if yaml.Unmarshal(line, &head) == nil && head.Kind != "" {
			if head.Kind == kind {
				return true
			}
			found = true
		}
	}
	return !found && bytes.Contains(data, []byte(kind))
}

func (d *Document) parse(data []byte, wantedKind string, discovering bool) (bool, error) {
	var tree yamlv3.Node
	if err := yamlv3.Unmarshal(data, &tree); err != nil {
		if discovering && !couldDeclareKind(data, wantedKind) {
			return false, nil
		}
		return false, err
	}
	if len(tree.Content) == 0 || tree.Content[0].Kind != yamlv3.MappingNode {
		return false, nil
	}
	node := tree.Content[0]
	var head struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
	}
	if err := node.Decode(&head); err != nil {
		if discovering && !couldDeclareKind(data, wantedKind) {
			return false, nil
		}
		return false, err
	}
	group, _, _ := strings.Cut(head.APIVersion, "/")
	if group != Group || wantedKind != "" && head.Kind != wantedKind {
		return false, nil
	}
	if head.APIVersion != APIVersion {
		return false, fmt.Errorf("unsupported plugin apiVersion %q (use %s)", head.APIVersion, APIVersion)
	}
	encoded, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return false, err
	}
	var object struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Metadata   metav1.ObjectMeta `json:"metadata"`
		Spec       json.RawMessage   `json:"spec"`
	}
	fields, err := strictjson.UnmarshalStrict(encoded, &object)
	if err != nil {
		return false, err
	}
	if len(fields) != 0 {
		return false, errors.Join(fields...)
	}
	switch object.Kind {
	case ClientConfig, Resource, View, Column, Unit, Target:
	default:
		return false, fmt.Errorf("unsupported plugin kind %q (expected ClientConfig, Resource, View, Column, Unit or Target)", object.Kind)
	}
	if problems := validation.IsDNS1123Subdomain(object.Metadata.Name); len(problems) > 0 {
		return false, fmt.Errorf("%s metadata.name %q: %s", object.Kind, object.Metadata.Name, strings.Join(problems, ", "))
	}
	if ns := object.Metadata.Namespace; ns != "" && len(validation.IsDNS1123Label(ns)) != 0 {
		return false, fmt.Errorf("invalid metadata.namespace %q", ns)
	}
	if len(object.Spec) == 0 || object.Spec[0] != '{' {
		return false, fmt.Errorf("%s requires a spec object", object.Kind)
	}
	d.Kind, d.Name, d.Namespace = object.Kind, object.Metadata.Name, object.Metadata.Namespace
	d.Spec, d.JSON = object.Spec, encoded
	return true, nil
}
