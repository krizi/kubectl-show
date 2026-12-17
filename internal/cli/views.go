package cli

import (
	"fmt"
	"io/fs"
	"strings"
	"text/tabwriter"

	"github.com/krizi/kubectl-orm/internal/show"
	"github.com/spf13/cobra"
)

func newDisplayListCommand(bundled fs.FS, name string) *cobra.Command {
	var showColumns bool
	cmd := &cobra.Command{
		Use:   name + " [RESOURCE]",
		Short: "List available " + name + ", optionally for one resource type",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			settings, err := loadSettings(cmd)
			if err != nil {
				return err
			}
			c, err := show.LoadCatalog(bundled, settings)
			if err != nil {
				return err
			}
			var resource string
			if len(args) == 1 {
				resource = args[0]
			}
			if showColumns {
				rows, err := c.DescribeLayouts(resource, bool(settings.Table.ShowKind))
				if err != nil {
					return err
				}
				table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
				if _, err := fmt.Fprintln(table, "LAYOUT\tCOLUMNS\tCOLUMN REFS"); err != nil {
					return err
				}
				for _, row := range rows {
					refs := strings.Join(row.References, ", ")
					if refs == "" {
						refs = "-"
					}
					if _, err := fmt.Fprintf(table, "%s\t%s\t%s\n", row.Name, strings.Join(row.Headers, ", "), refs); err != nil {
						return err
					}
				}
				return table.Flush()
			}
			list := c.LayoutNames
			if name == "columns" {
				list = c.ColumnNames
			}
			names, err := list(resource)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.Join(names, "\n"))
			return err
		},
	}
	if name == "layouts" {
		cmd.Aliases = []string{"views-available"}
		cmd.Flags().BoolVar(&showColumns, "show-columns", false, "List each layout's table headers and named column references")
		cmd.Example = "  kubectl orm layouts pod --show-columns"
	}
	return cmd
}
