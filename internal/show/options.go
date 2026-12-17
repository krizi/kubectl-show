// Package show loads the catalog and renders Kubernetes objects from the API or local files.
package show

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// Options selects Kubernetes objects and configures their display.
type Options struct {
	Config    *genericclioptions.ConfigFlags
	Settings  pluginconfig.Config
	Filenames []string

	Views             []string
	Columns           []string
	Query             string
	FlatQuery         bool
	ORMDiscover       bool
	WatchInterval     time.Duration
	Relations         []string
	AllRelations      bool
	ShowRelationNames bool
	RelationNamesSet  bool
	MaxDepth          int
	SortBy            string
	NoHeaders         bool
	ShowKind          bool
	Color             string
	NoColor           bool

	Selector      string
	FieldSelector string
	AllNamespaces bool

	Watch   bool
	Offline bool
}

// Run fetches and displays the resources selected by the arguments and options.
func (o *Options) Run(ctx context.Context, bundled fs.FS, in io.Reader, w io.Writer, args []string) error {
	for i, name := range o.Relations {
		name = strings.TrimSpace(name)
		kind, id, named := strings.Cut(name, "@")
		if (!named || kind != "") && len(validation.IsDNS1123Subdomain(strings.ToLower(kind))) != 0 || named && id == "" {
			return fmt.Errorf("invalid --relations entry %q: expected a kind, @relation-id or kind@relation-id", name)
		}
		o.Relations[i] = name
	}
	if len(args) == 0 && len(o.Relations) > 0 && (o.Offline || len(o.Filenames) == 0) {
		if strings.Contains(o.Relations[0], "@") {
			return errors.New("select a starting resource for named --relations, e.g. kubectl orm cnp --relations @selected-endpoints")
		}
		args = o.Relations[:1]
	}
	if err := o.validate(args); err != nil {
		return err
	}
	err := o.show(ctx, bundled, in, w, args)
	if o.Offline {
		return err
	}
	return describeAPIError(err)
}

func (o *Options) tableOptions(w io.Writer) tableOptions {
	enabled := o.Color == "always"
	if o.Color == "auto" || o.Color == "" {
		file, ok := w.(*os.File)
		enabled = ok && term.IsTerminal(int(file.Fd())) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	}
	colors := o.Settings.EffectiveColors()
	for category, value := range colors {
		colors[category] = ""
		if enabled && !o.NoColor {
			code, _ := pluginconfig.Foreground(value) // Validated when the profile was loaded.
			colors[category] = "\x1b[" + code + "m"
		}
	}
	return tableOptions{noHeaders: o.NoHeaders, showKind: o.ShowKind, colors: colors}
}

func (o *Options) validate(args []string) error {
	if o.MaxDepth < 0 || o.MaxDepth != 0 && !o.AllRelations {
		return errors.New("--max-depth requires --all-relations and a nonnegative number of hops")
	}
	switch o.Color {
	case "", "auto", "always", "never":
	default:
		return fmt.Errorf("invalid --color %q: choose auto, always or never", o.Color)
	}
	if o.Offline && len(o.Filenames) == 0 {
		return errors.New("--offline requires at least one -f file, directory or stdin (-)")
	}
	if o.Offline && o.Watch {
		return errors.New("--watch requires a live API connection")
	}
	if len(args) == 0 && len(o.Filenames) == 0 {
		return errors.New("specify a resource, e.g. kubectl orm pod --column image")
	}
	if o.SortBy != "" && o.Watch {
		return errors.New("--sort-by requires a finite resource list")
	}
	return nil
}
