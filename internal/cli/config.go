package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/show"
	"github.com/spf13/cobra"
)

func newConfigCommand(bundled fs.FS) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "config",
		Short:   "Show the settings file, catalog paths, default views, unit ranges, colors and time formats",
		Long:    "Show the active plugin settings offline. Catalog paths appear in lookup order. The * row gives the default views for every resource without its own entry. Each unit range starts at the inclusive FROM threshold.",
		Example: "  kubectl orm config\n  kubectl orm config init\n  kubectl orm config --config ./project.yaml",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			settings, err := loadSettings(cmd)
			if err != nil {
				return err
			}
			return writeConfig(cmd.OutOrStdout(), bundled, settings)
		},
	}
	cmd.AddCommand(newConfigInitCommand(bundled), newConfigValidateCommand(bundled))
	return cmd
}

func newConfigInitCommand(bundled fs.FS) *cobra.Command {
	return &cobra.Command{
		Use:     "init",
		Short:   "Create the example settings file if it is missing",
		Long:    "Create the bundled example in the user configuration directory. Use --config to choose a different file. An existing destination produces an error.",
		Example: "  kubectl orm config init",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := settingsPath(cmd)
			if err != nil {
				return err
			}
			example, err := fs.ReadFile(bundled, "config.example.yaml")
			if err != nil {
				return fmt.Errorf("read bundled example: %w", err)
			}
			created, err := pluginconfig.Init(path, example)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created %s\n", created)
			return err
		},
	}
}

func writeConfig(out io.Writer, bundled fs.FS, settings pluginconfig.Config) error {
	dirs, err := settings.CatalogDirectories()
	if err != nil {
		return err
	}
	file := settings.Path
	if file == "" {
		file = "none"
		if path := pluginconfig.UserDir(); path != "" {
			file += " (searched " + path + ")"
		}
	}

	var report strings.Builder
	fmt.Fprintf(&report, "Config file\t%s\n\nCATALOG SOURCE\tPATH\tSTATUS\nbundled\t(embedded)\tpresent\n", file)
	for _, dir := range dirs {
		status := "present"
		if err := dir.Check(); errors.Is(err, fs.ErrNotExist) {
			status = "missing"
		} else if err != nil {
			status = err.Error()
		}
		fmt.Fprintf(&report, "%s\t%s\t%s\n", dir.Source, dir.Path, status)
	}

	fmt.Fprintln(&report, "\nRESOURCE\tDEFAULT VIEWS")
	for _, resource := range slices.Sorted(maps.Keys(settings.Views.ByResource)) {
		fmt.Fprintf(&report, "%s\t%s\n", resource, strings.Join(settings.Views.ByResource[resource], ", "))
	}
	fallback := strings.Join(settings.Views.Fallback(), ", ")
	if fallback == "" {
		fallback = "(identity columns)"
	}
	fmt.Fprintf(&report, "* (all other resources)\t%s\n", fallback)

	clock := settings.Time.WithDefaults("", "")
	catalog, err := show.LoadCatalog(bundled, settings)
	if err != nil {
		if errors.Is(err, show.ErrInvalidUnitRanges) {
			return err
		}
		// The report also diagnoses missing or unreadable catalog directories.
		fmt.Fprintf(&report, "\nUnit ranges unverified (catalog unavailable): %v\n", err)
	} else {
		clock = catalog.TimestampSettings()
		ranges, err := catalog.UnitRanges()
		if err != nil {
			return err
		}
		fmt.Fprintln(&report, "\nUNIT FAMILY\tFROM\tTO\tUNIT\tDECIMALS\tFACTOR\tFROM BASE\tTO BASE")
		for _, r := range ranges {
			places := "auto"
			if r.Decimals >= 0 {
				places = strconv.Itoa(r.Decimals)
			}
			fmt.Fprintf(&report, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Family,
				cmp.Or(r.From, "-"), cmp.Or(r.To, "-"), r.Unit, places, cmp.Or(r.Factor, "-"), r.FromBase, cmp.Or(r.ToBase, "-"))
		}
	}

	fmt.Fprintln(&report, "\nCATEGORY\tCOLOR")
	colors := settings.EffectiveColors()
	for _, name := range slices.Sorted(maps.Keys(colors)) {
		fmt.Fprintf(&report, "%s\t%s\n", name, colors[name])
	}

	fmt.Fprintf(&report, "\nTIME SETTING\tVALUE\npreferred\t%s\nabsolute\t%q\nrelative\t%s\n", clock.Preferred, clock.Absolute, clock.Relative)

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := io.WriteString(table, report.String()); err != nil {
		return err
	}
	return table.Flush()
}
