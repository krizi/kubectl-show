package pluginconfig

import (
	"fmt"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// UnitRange selects a display unit from an inclusive threshold in its family.
type UnitRange struct {
	From     string `yaml:"from" json:"from"`
	To       string `yaml:"to,omitempty" json:"to,omitempty"`
	Unit     string `yaml:"unit" json:"unit"`
	Decimals int    `yaml:"decimals" json:"decimals"`
}

// MaxUnitDecimals bounds the requested fixed precision before rendering.
const MaxUnitDecimals = 18

func validateUnitText(field, value string) error {
	if strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("%s contains a control character in %q", field, value)
	}
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s cannot be empty", field)
	}
	return nil
}

func (r *UnitRange) UnmarshalYAML(node *yaml.Node) error {
	var fields map[string]yaml.Node
	if err := node.Decode(&fields); err != nil {
		return err
	}
	for key, field := range fields {
		switch key {
		case "from", "to", "unit", "decimals":
			if field.Kind == yaml.AliasNode {
				fields[key] = *field.Alias
			}
		default:
			return fmt.Errorf("line %d: unknown unit range field %q", node.Line, key)
		}
	}
	from, unit, decimals := fields["from"], fields["unit"], fields["decimals"]
	for _, bound := range []string{"from", "to"} {
		field, present := fields[bound]
		if !present {
			continue
		}
		switch field.ShortTag() {
		case "!!str", "!!int", "!!float":
			if err := validateUnitText("unit range "+bound, field.Value); err != nil {
				return fmt.Errorf("line %d: %w", node.Line, err)
			}
		default:
			return fmt.Errorf("line %d: unit range %s must be a number or quantity", node.Line, bound)
		}
	}
	if unit.ShortTag() != "!!str" {
		return fmt.Errorf("line %d: unit range needs a string unit ID", node.Line)
	}
	if err := validateUnitText("unit range ID", unit.Value); err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	var places int
	if decimals.ShortTag() != "!!int" || decimals.Decode(&places) != nil || places < 0 || places > MaxUnitDecimals {
		return fmt.Errorf("line %d: unit range decimals must be an integer from 0 to %d", node.Line, MaxUnitDecimals)
	}
	*r = UnitRange{From: from.Value, To: fields["to"].Value, Unit: unit.Value, Decimals: places}
	return nil
}
