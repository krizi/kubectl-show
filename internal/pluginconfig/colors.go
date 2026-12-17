package pluginconfig

import (
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// EffectiveColors overlays the user's categories on the bundled palette.
func (c Config) EffectiveColors() map[string]string {
	colors := map[string]string{"error": "red", "fatal": "bright-red", "warning": "yellow", "highlight": "green", "note": "cyan"}
	maps.Copy(colors, c.Colors)
	return colors
}

// Foreground accepts terminal color names and RGB values, never control sequences.
func Foreground(value string) (string, error) {
	if len(value) == 7 && value[0] == '#' {
		if rgb, err := hex.DecodeString(value[1:]); err == nil {
			return fmt.Sprintf("38;2;%d;%d;%d", rgb[0], rgb[1], rgb[2]), nil
		}
	}
	name, bright := strings.CutPrefix(value, "bright-")
	if i := slices.Index([]string{"black", "red", "green", "yellow", "blue", "magenta", "cyan", "white"}, name); i >= 0 {
		if bright {
			return strconv.Itoa(90 + i), nil
		}
		return strconv.Itoa(30 + i), nil
	}
	return "", fmt.Errorf("expected a terminal color name or #RRGGBB, got %q", value)
}
