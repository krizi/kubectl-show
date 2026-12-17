package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/show"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

const timeFormatHelp = "Display timestamps as absolute or relative (default: client configuration)"

func loadDisplaySettings(cmd *cobra.Command) (pluginconfig.Config, error) {
	settings, err := loadSettings(cmd)
	if err != nil {
		return settings, err
	}
	if flag := cmd.Flags().Lookup("time-format"); flag != nil && flag.Changed {
		mode := flag.Value.String()
		if mode != "absolute" && mode != "relative" {
			return settings, fmt.Errorf("invalid --time-format %q: choose absolute or relative", mode)
		}
		settings.Time.Preferred = mode
	}
	return settings, nil
}

func newShowCommand(bundled fs.FS, config *genericclioptions.ConfigFlags) *cobra.Command {
	o := &show.Options{Config: config}
	var viewArgs, columnArgs []string
	root := &cobra.Command{
		Use:   "orm RESOURCE[/NAME] [NAME ...] [flags]\n  kubectl orm [RESOURCE[/NAME]] -f FILE [-f FILE ...] [--offline] [flags]",
		Short: "Query Kubernetes objects, run views and check manifest references",
		Long:  "Query related Kubernetes objects from the cluster or local manifests. Use 'kubectl orm views' for saved queries and 'kubectl orm layouts' for resource tables. KUBECTL_ORM_VIEWS_DIR selects a local catalog.",
		Example: `  kubectl orm query "FROM Pod p INNER JOIN Deployment d"
  kubectl orm view events
  kubectl orm check --offline -f manifests/
  kubectl orm view pod-placement
  kubectl orm view container-images -A
  kubectl orm view secret-refs -f manifests/
  kubectl orm pods --column pod/cpu-usage,container/image
  kubectl orm pod/web --relations deploy,secrets,configmaps
  kubectl orm deploy/web --all-relations
  kubectl orm --offline -f snapshot.yaml --query 'pods -> secrets'
  kubectl orm relations deploy pods`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("max-depth") && !o.AllRelations {
				return errors.New("--max-depth requires --all-relations")
			}
			if cmd.Flags().Changed("query") && strings.TrimSpace(o.Query) == "" {
				return errors.New("--query requires a resource expression")
			}
			if cmd.Flags().Changed("relations") && len(o.Relations) == 0 {
				return errors.New("--relations requires a comma-separated list of resource kinds or named relations")
			}
			o.RelationNamesSet = cmd.Flags().Changed("show-relation-names")
			if !o.RelationNamesSet {
				o.ShowRelationNames = len(o.Relations) > 0
			}
			var err error
			if o.Views, err = selectionNames(viewArgs, "layout"); err != nil {
				return err
			}
			if o.Columns, err = selectionNames(columnArgs, "column"); err != nil {
				return err
			}
			settings, err := loadDisplaySettings(cmd)
			if err != nil {
				return err
			}
			o.Settings = settings
			if !cmd.Flags().Changed("no-headers") {
				o.NoHeaders = bool(settings.Table.NoHeaders)
			}
			if !cmd.Flags().Changed("show-kind") {
				o.ShowKind = bool(settings.Table.ShowKind)
			}
			return o.Run(cmd.Context(), bundled, cmd.InOrStdin(), cmd.OutOrStdout(), args)
		},
	}
	f := root.Flags()
	f.SetNormalizeFunc(layoutFlagName)
	f.StringArrayVar(&viewArgs, "layout", nil, "Resource table layouts from 'kubectl orm layouts' (alias --view). Repeatable, accepts kind/layout selections")
	f.StringArrayVar(&columnArgs, "column", nil, "Repeatable, comma-separated column names or kind/column selections. Can be combined with --layout")
	f.StringVar(&o.Query, "query", "", "Show related kinds with -> or <-. Group sibling paths in parentheses, e.g. 'httproute -> (gateway -> secret, svc -> pod)'")
	f.StringSliceVar(&o.Relations, "relations", nil, "Show related kinds or direct catalog relations, e.g. pods, @peer-endpoints or pods@peer-endpoints")
	f.BoolVar(&o.ShowRelationNames, "show-relation-names", false, "Show the matching relation for each row (enabled by default with --relations and view relation paths)")
	f.BoolVar(&o.AllRelations, "all-relations", false, "Follow incoming and outgoing relations recursively and show the related objects as a tree")
	f.IntVar(&o.MaxDepth, "max-depth", 0, "Maximum relation hops from the selection with --all-relations (0 means unlimited)")
	f.BoolVar(&o.NoHeaders, "no-headers", false, "Omit the table header")
	f.BoolVar(&o.ShowKind, "show-kind", false, "Show the resource kind")
	f.String("time-format", "", timeFormatHelp)
	root.PersistentFlags().StringVar(&o.Color, "color", "auto", "Color output: auto (terminal only), always or never")
	root.PersistentFlags().BoolVar(&o.NoColor, "no-color", false, "Disable all output colors")
	f.StringVarP(config.Namespace, "namespace", "n", "", "Select a namespace and use it for namespaced manifests that omit metadata.namespace")
	f.BoolVarP(&o.AllNamespaces, "all-namespaces", "A", false, "List resources across namespaces")
	f.StringVarP(&o.Selector, "selector", "l", "", "Filter by label selector")
	f.StringVar(&o.FieldSelector, "field-selector", "", "Filter by field selector")
	f.StringSliceVarP(&o.Filenames, "filename", "f", nil, "Read manifests from a file, directory or stdin (-). Live lookups also accept URLs")
	f.BoolVar(&o.Offline, "offline", false, "Display and resolve relations using only objects supplied with -f")
	f.BoolVarP(&o.Watch, "watch", "w", false, "Show the current table followed by labeled watch events")
	f.StringVar(&o.SortBy, "sort-by", "", "Sort each resource kind by a JSONPath field")
	root.MarkFlagsMutuallyExclusive("query", "relations", "all-relations", "watch")

	return root
}
