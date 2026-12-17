// Package pluginconfig reads kubectl-orm's user and project settings.
package pluginconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

type Config struct {
	Path     string             `yaml:"-"`
	Document *manifest.Document `yaml:"-"`
	Catalog  struct {
		Paths stringList `yaml:"paths"`
	} `yaml:"catalog"`
	Table struct {
		NoHeaders boolean `yaml:"noHeaders"`
		ShowKind  boolean `yaml:"showKind"`
	} `yaml:"table"`
	Views     Views                  `yaml:"views"`
	Colors    map[string]string      `yaml:"colors"`
	Units     map[string][]UnitRange `yaml:"units"`
	Time      TimeSettings           `yaml:"time"`
	Relations struct {
		Discover boolean `yaml:"discover"`
	} `yaml:"relations"`
}

type Views struct {
	Default    stringList            `yaml:"default"`
	ByResource map[string]stringList `yaml:"byResource"`
}

type boolean bool

func (b *boolean) UnmarshalYAML(n *yaml.Node) error {
	if n.ShortTag() != "!!bool" {
		return fmt.Errorf("line %d: expected true or false", n.Line)
	}
	return n.Decode((*bool)(b))
}

// ForKind uses the API identity, independent of the spelling on the command line.
func (v Views) ForKind(kind schema.GroupKind) []string {
	group := kind.Group
	if group == "" {
		group = "core"
	}
	if names, ok := v.ByResource[group+"/"+strings.ToLower(kind.Kind)]; ok {
		return names
	}
	return v.Fallback()
}

// Fallback applies to every kind without a resource-specific selection.
func (v Views) Fallback() []string {
	return v.Default
}

// YAML normally coerces numbers to strings and silently drops null list items.
type stringList []string

func (s *stringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.SequenceNode {
		return fmt.Errorf("line %d: expected a list of strings", n.Line)
	}
	values := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		if item.Kind == yaml.AliasNode {
			item = item.Alias
		}
		if item.ShortTag() != "!!str" || strings.TrimSpace(item.Value) == "" {
			return fmt.Errorf("line %d: expected a non-empty string", item.Line)
		}
		values = append(values, item.Value)
	}
	*s = values
	return nil
}

// UserDir is shared by the native settings file and user catalog.
func UserDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "kubectl-orm")
}

func DefaultPath() string {
	if dir := UserDir(); dir != "" {
		return filepath.Join(dir, "config.yaml")
	}
	return ""
}

// Load selects a ClientConfig by kind. Only the default search is optional.
func Load(path string) (Config, error) {
	search := path
	if search == "" {
		search = UserDir()
	}
	if search == "" {
		return Config{}, nil
	}
	if path != "" {
		info, err := os.Stat(path)
		if err != nil {
			return Config{}, fmt.Errorf("read plugin config: %w", err)
		}
		if info.IsDir() {
			return Config{}, fmt.Errorf("--config expects a ClientConfig file, got directory %s", path)
		}
	}
	docs, err := manifest.ReadClientConfigs(search)
	if path == "" && errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(search); errors.Is(statErr, os.ErrNotExist) {
			return Config{}, nil
		}
	}
	if err != nil {
		return Config{}, fmt.Errorf("read plugin config: %w", err)
	}
	var client *manifest.Document
	for i := range docs {
		if client != nil {
			return Config{}, fmt.Errorf("multiple ClientConfig manifests: %s and %s; select one with --config", client.Location(), docs[i].Location())
		}
		client = &docs[i]
	}
	if client == nil {
		if path == "" {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("%s: expected a %s ClientConfig manifest", path, manifest.APIVersion)
	}
	return FromDocument(*client)
}

// FromDocument resolves catalog paths once, relative to the search root.
func FromDocument(doc manifest.Document) (Config, error) {
	doc.Root = manifest.CatalogRoot(doc.Path, []string{UserDir(), os.Getenv(EnvironmentCatalog)}, doc.Root)
	cfg, err := decode(doc.Spec)
	if err != nil {
		return Config{}, fmt.Errorf("plugin config %s: %w", doc.Location(), err)
	}
	if err := doc.Validate(); err != nil {
		return Config{}, err
	}
	cfg.Path, cfg.Document = doc.Path, &doc
	for i, dir := range cfg.Catalog.Paths {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(doc.Root, dir)
		}
		cfg.Catalog.Paths[i] = filepath.Clean(dir)
	}
	return cfg, nil
}

func decode(data []byte) (Config, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, nil
		}
		return Config{}, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return Config{}, err
		}
		return Config{}, errors.New("expected a single YAML document")
	}
	// yaml.v3 skips null fields before invoking their typed unmarshalers.
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Config{}, err
	}
	if err := rejectNulls(&doc); err != nil {
		return Config{}, err
	}
	for name, value := range cfg.Colors {
		if len(validation.IsDNS1123Label(name)) != 0 {
			return Config{}, fmt.Errorf("colors: invalid category name %q, expected a lowercase DNS label", name)
		}
		if _, err := Foreground(value); err != nil {
			return Config{}, fmt.Errorf("colors.%s: %w", name, err)
		}
	}
	if cfg.Views.Default != nil {
		if err := validateViewNames(cfg.Views.Default); err != nil {
			return Config{}, fmt.Errorf("views.default: %w", err)
		}
	}
	for key, names := range cfg.Views.ByResource {
		group, kind, _ := strings.Cut(key, "/")
		if len(validation.IsDNS1123Subdomain(group)) != 0 || len(validation.IsDNS1035Label(kind)) != 0 {
			return Config{}, fmt.Errorf("views.byResource: invalid key %q, expected group/lowercase-kind (for example core/pod)", key)
		}
		if err := validateViewNames(names); err != nil {
			return Config{}, fmt.Errorf("views.byResource[%s]: %w", key, err)
		}
	}
	for family, ranges := range cfg.Units {
		if err := validateUnitText("units family name", family); err != nil {
			return Config{}, err
		}
		if len(ranges) == 0 {
			return Config{}, fmt.Errorf("units.%s: expected at least one range", family)
		}
	}
	if err := cfg.Time.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func rejectNulls(node *yaml.Node) error {
	if node.ShortTag() == "!!null" {
		return fmt.Errorf("line %d: unexpected null value", node.Line)
	}
	for _, child := range node.Content {
		if err := rejectNulls(child); err != nil {
			return err
		}
	}
	return nil
}

func validateViewNames(names []string) error {
	if len(names) == 0 {
		return errors.New("expected at least one view name")
	}
	for _, name := range names {
		if strings.TrimSpace(name) != name || strings.ContainsAny(name, "/,") {
			return fmt.Errorf("expected an unqualified view name, got %q", name)
		}
	}
	return nil
}
