package cli

import (
	"bytes"
	"fmt"
	"io/fs"

	"github.com/krizi/kubectl-orm/internal/show"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

func newConfigValidateCommand(bundled fs.FS) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "validate [file-or-directory]",
		Short:   "Validate plugin manifests and their catalog references offline",
		Long:    "Check the active configuration or add a file or directory as the highest-priority catalog. An explicit input exports only the manifests it contains.",
		Example: "  kubectl orm config validate --config ./profile.yaml\n  kubectl orm config validate ./views/cost.yaml -o yaml",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "" && output != "yaml" {
				return fmt.Errorf("unsupported validation output %q (use yaml)", output)
			}
			path, err := settingsPath(cmd)
			if err != nil {
				return err
			}
			var input string
			if len(args) != 0 {
				input = args[0]
			}
			docs, err := show.ValidateConfig(bundled, path, input)
			if err != nil {
				return err
			}
			if output == "" {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Validated %d configuration manifests.\n", len(docs))
				return err
			}
			var report bytes.Buffer
			for i, doc := range docs {
				data, err := yaml.JSONToYAML(doc.JSON)
				if err != nil {
					return fmt.Errorf("%s: %w", doc.Location(), err)
				}
				if i != 0 {
					report.WriteString("---\n")
				}
				report.Write(data)
			}
			_, err = report.WriteTo(cmd.OutOrStdout())
			return err
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Emit the validated Kubernetes manifests (yaml)")
	return cmd
}
