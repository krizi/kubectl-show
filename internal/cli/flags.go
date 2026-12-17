package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/pflag"
)

// Retain the old flag spellings as aliases for the same repeatable flag.
func layoutFlagName(_ *pflag.FlagSet, name string) pflag.NormalizedName {
	switch name {
	case "view":
		name = "layout"
	case "show-views":
		name = "show-layouts"
	}
	return pflag.NormalizedName(name)
}

// StringArray preserves each occurrence, including an explicitly empty argument.
func selectionNames(args []string, flag string) ([]string, error) {
	var names []string
	for _, arg := range args {
		for name := range strings.SplitSeq(arg, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				if flag == "layout" {
					return nil, fmt.Errorf("empty layout name in --layout (alias --view)")
				}
				return nil, fmt.Errorf("empty %s name in --%s", flag, flag)
			}
			names = append(names, name)
		}
	}
	return names, nil
}
