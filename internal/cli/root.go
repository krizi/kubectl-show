// Package cli defines the kubectl-orm commands and their flags.
package cli

import (
	"errors"
	"io/fs"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// NewCommand builds the plugin command tree with its embedded definitions and version.
func NewCommand(args []string, bundled fs.FS, version string) *cobra.Command {
	config := genericclioptions.NewConfigFlags(true)
	root := newShowCommand(bundled, config)
	root.Annotations = map[string]string{cobra.CommandDisplayNameAnnotation: "kubectl orm"}
	root.SilenceErrors, root.SilenceUsage = true, true
	root.CompletionOptions.DisableDefaultCmd = true
	addClusterFlags(root, config)
	settings := newConfigCommand(bundled)
	layouts := newDisplayListCommand(bundled, "layouts")
	columns := newDisplayListCommand(bundled, "columns")
	relations := newRelationsCommand(bundled, config)
	const profileHelp = "Select a ClientConfig file (default: search the kubectl-orm user directory)"
	settings.PersistentFlags().String("config", "", profileHelp)
	for _, cmd := range []*cobra.Command{root, layouts, columns, relations} {
		cmd.Flags().String("config", "", profileHelp)
	}

	root.Version = version
	root.Flags().Bool("version", false, "Print the plugin version")
	root.SetVersionTemplate("{{.Version}}\n")
	root.AddCommand(settings, layouts, columns, relations, newVersionCommand(version))
	for _, name := range []string{"entities", "describe", "query", "explain", "shell", "watch", "view", "check"} {
		root.AddCommand(newORMCommand(name, bundled, config))
	}
	if len(args) == 0 {
		args = []string{"--help"}
	}
	root.SetArgs(args)
	return root
}

// Only commands which contact the API need cluster selection.
func addClusterFlags(cmd *cobra.Command, config *genericclioptions.ConfigFlags) {
	cmd.Flags().StringVar(config.KubeConfig, "kubeconfig", "", "Use this kubeconfig file")
	cmd.Flags().StringVar(config.Context, "context", "", "Use this kubeconfig context")
}

func settingsPath(cmd *cobra.Command) (string, error) {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return "", err
	}
	if path == "" && cmd.Flags().Changed("config") {
		return "", errors.New("--config requires a file path")
	}
	return path, nil
}

func loadSettings(cmd *cobra.Command) (pluginconfig.Config, error) {
	path, err := settingsPath(cmd)
	if err != nil {
		return pluginconfig.Config{}, err
	}
	return pluginconfig.Load(path)
}
