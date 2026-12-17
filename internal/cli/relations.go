package cli

import (
	"fmt"
	"io"
	"io/fs"
	"strings"
	"text/tabwriter"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/show"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/discovery"
)

func newRelationsCommand(bundled fs.FS, config *genericclioptions.ConfigFlags) *cobra.Command {
	var showLayouts, discover bool
	cmd := &cobra.Command{
		Use:     "relations [RESOURCE [TARGET]]",
		Short:   "List configured resource connections or print a query path",
		Long:    "List resource connections by API group from the bundled and local catalogs. One resource shows its direct neighbors in both directions. Two resources print a query path. Use --discover to include APIs installed in the current cluster.",
		Example: "  kubectl orm relations\n  kubectl orm relations --discover\n  kubectl orm relations po\n  kubectl orm relations deploy pods --show-layouts",
		Args:    cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if showLayouts && len(args) != 2 {
				return fmt.Errorf("--show-layouts requires RESOURCE and TARGET")
			}
			settings, err := loadSettings(cmd)
			if err != nil {
				return err
			}
			c, err := show.LoadCatalog(bundled, settings)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("discover") {
				discover = bool(settings.Relations.Discover)
			}
			if discover {
				client, err := config.ToDiscoveryClient()
				if err != nil {
					return err
				}
				if err := c.Discover(client); err != nil {
					if !discovery.IsGroupDiscoveryFailedError(err) {
						return err
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: partial API discovery: %v\n", err)
				}
			}
			out := cmd.OutOrStdout()
			if len(args) == 2 {
				path, err := c.RelationPath(args[0], args[1])
				if err != nil {
					return err
				}
				return writeRelationPath(out, c, path, showLayouts)
			}
			var resource string
			if len(args) == 1 {
				resource = args[0]
				if resource == "" {
					return fmt.Errorf("expected a resource name")
				}
			}
			rows, err := c.Relations(resource)
			if err != nil {
				return err
			}
			return writeRelations(out, resource, rows)
		},
	}
	cmd.Flags().SetNormalizeFunc(layoutFlagName)
	addClusterFlags(cmd, config)
	cmd.Flags().BoolVar(&showLayouts, "show-layouts", false, "List resource table layouts on the path (alias --show-views)")
	cmd.Flags().BoolVar(&discover, "discover", false, "Include resource types, versions and aliases discovered in the current cluster")
	return cmd
}

func writeRelationPath(out io.Writer, c *show.Catalog, path orm.RelationPath, showLayouts bool) error {
	if _, err := fmt.Fprintln(out, path.Query); err != nil || !showLayouts {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "\nRESOURCE\tLAYOUTS"); err != nil {
		return err
	}
	for _, level := range path.Levels {
		layouts := c.LayoutNamesForKind(level.Kind)
		if _, err := fmt.Fprintf(table, "%s\t%s\n", level.Resource, strings.Join(layouts, ", ")); err != nil {
			return err
		}
	}
	return table.Flush()
}

func writeRelations(out io.Writer, resource string, rows []orm.Relation) error {
	if len(rows) == 0 {
		if resource == "" {
			_, err := fmt.Fprintln(out, "No configured relations.")
			return err
		}
		_, err := fmt.Fprintf(out, "No configured relations for %q.\n", resource)
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	header := "QUERY\tRELATIONS"
	if resource == "" {
		header = "GROUP\t" + header
	}
	if _, err := fmt.Fprintln(table, header); err != nil {
		return err
	}
	for _, row := range rows {
		if resource == "" {
			if _, err := fmt.Fprintf(table, "%s\t", row.Group); err != nil {
				return err
			}
		}
		description := strings.Join(row.IDs, ", ")
		if description == "" {
			description = "-"
		}
		if _, err := fmt.Fprintf(table, "%s\t%s\n", row.Query, description); err != nil {
			return err
		}
	}
	return table.Flush()
}
