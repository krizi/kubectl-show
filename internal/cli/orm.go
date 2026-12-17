package cli

import (
	"errors"
	"io/fs"
	"strings"
	"time"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/show"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

type exitError struct {
	error
	code int
}

func (e exitError) ExitCode() int { return e.code }

func newORMCommand(name string, bundled fs.FS, config *genericclioptions.ConfigFlags) *cobra.Command {
	o := &show.Options{Config: config, Watch: name == "watch"}
	var policy string
	var showColumns bool
	args := cobra.ExactArgs(1)
	usage, short := "query EXPRESSION", "Join Kubernetes entities by their mapped associations"
	switch name {
	case "entities":
		usage, short, args = "entities", "List Kubernetes and virtual ORM entity types", cobra.NoArgs
	case "describe":
		usage, short = "describe ENTITY", "Show entity properties, keys and named relationships"
	case "explain":
		usage, short = "explain EXPRESSION", "Show the ORM joins and the SQLite execution plan"
	case "shell":
		usage, short, args = "shell", "Read and execute ORM queries interactively", cobra.NoArgs
	case "watch":
		usage, short = "watch EXPRESSION", "Refresh a query and print changed results"
	case "view":
		usage, short = "view [NAME]\n  kubectl orm view describe NAME", "List, describe or run saved query views"
		args = func(cmd *cobra.Command, args []string) error {
			if len(args) == 2 && args[0] == "describe" {
				return nil
			}
			return cobra.MaximumNArgs(1)(cmd, args)
		}
	case "check":
		usage, short = "check -f FILE", "Check manifest references, including catalog-generated targets"
		args = func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return exitError{err, 2}
			}
			return nil
		}
	}
	cmd := &cobra.Command{Use: usage, Short: short, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
		settings, err := loadDisplaySettings(cmd)
		if err == nil {
			o.Settings = settings
			var text string
			if len(args) > 0 {
				text = args[0]
			}
			command := name
			if name == "view" {
				if len(args) == 2 {
					command, text = "view-describe", args[1]
				} else if showColumns {
					command = "view-columns"
				}
			}
			err = o.RunORM(cmd.Context(), bundled, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), command, text, policy)
		}
		if err != nil && name == "check" && !errors.Is(err, orm.ErrBrokenReferences) {
			return exitError{err, 2}
		}
		return err
	}}
	if name == "view" {
		cmd.Aliases = []string{"views"}
		cmd.Flags().BoolVar(&showColumns, "show-columns", false, "List the published query columns without contacting a cluster")
		cmd.Example = "  kubectl orm view\n  kubectl orm views --show-columns\n  kubectl orm view describe pod-placement\n  kubectl orm view pod-placement"
		cmd.ValidArgsFunction = func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
			if len(args) != 0 && !(len(args) == 1 && args[0] == "describe") {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			settings, err := loadSettings(cmd)
			if err != nil {
				return nil, cobra.ShellCompDirectiveError
			}
			catalog, err := show.LoadCatalog(bundled, settings)
			if err != nil {
				return nil, cobra.ShellCompDirectiveError
			}
			var names []string
			for _, name := range catalog.QueryViewNames() {
				if strings.HasPrefix(name, prefix) {
					names = append(names, name)
				}
			}
			return names, cobra.ShellCompDirectiveNoFileComp
		}
	}
	if name == "check" {
		cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return exitError{err, 2} })
	}
	f := cmd.Flags()
	if name == "view" || name == "query" {
		f.String("time-format", "", timeFormatHelp)
	}
	if name == "entities" || name == "describe" || name == "explain" || name == "shell" {
		f.BoolVar(&o.ORMDiscover, "discover", false, "Include API types reported by cluster discovery in the catalog")
	}
	if name == "watch" {
		f.DurationVar(&o.WatchInterval, "interval", 2*time.Second, "Delay between query snapshots")
	}
	if name != "check" && name != "entities" && name != "describe" {
		f.BoolVar(&o.FlatQuery, "flat", false, "Print one row per SQL match instead of grouping related objects")
	}
	f.String("config", "", "Select a ClientConfig file")
	f.StringArrayVarP(&o.Filenames, "filename", "f", nil, "Read manifests from a local file, directory or stdin (-), repeatable")
	f.BoolVar(&o.Offline, "offline", name == "check", "Use only local manifests and embedded catalogs")
	f.StringVarP(config.Namespace, "namespace", "n", "", "Select a namespace")
	f.BoolVarP(&o.AllNamespaces, "all-namespaces", "A", false, "Read all namespaces")
	addClusterFlags(cmd, config)
	if name != "entities" && name != "describe" && name != "explain" {
		f.StringVar(&policy, "policy", "", "Local policy with provided objects and check allowances")
	}
	return cmd
}
