package show

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"
	"unicode"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"k8s.io/apimachinery/pkg/api/resource"
)

type definitions struct {
	Units []unitSpec  `yaml:"units"`
	Types []valueType `yaml:"types"`
}

// ErrInvalidUnitRanges identifies settings that cannot be used with the loaded unit catalog.
var ErrInvalidUnitRanges = errors.New("invalid unit ranges")

type unitSpec struct {
	unitVariant `yaml:",inline"`
	UnitType    string `yaml:"unitType"`
}

type unitVariant struct {
	ID          string        `yaml:"id"`
	Factor      string        `yaml:"factor"`
	FromBase    string        `yaml:"fromBase"`
	ToBase      string        `yaml:"toBase"`
	Range       *unitInterval `yaml:"range"`
	Decimals    *int          `yaml:"decimals"`
	Label       string        `yaml:"label"`
	Icon        string        `yaml:"icon"`
	Render      string        `yaml:"render"`
	Orientation string        `yaml:"orientation"`
}

type unitInterval struct {
	From string `yaml:"from"`
	To   string `yaml:"to"`
}

type unitFamilySpec struct {
	Default     string        `yaml:"default"`
	Input       string        `yaml:"input"`
	SelectBy    string        `yaml:"selectBy"`
	Preferred   string        `yaml:"preferred"`
	Absolute    string        `yaml:"absolute"`
	FromBase    string        `yaml:"fromBase"`
	ToBase      string        `yaml:"toBase"`
	InputUnit   string        `yaml:"inputUnit"`
	Render      string        `yaml:"render"`
	Orientation string        `yaml:"orientation"`
	Types       []unitVariant `yaml:"types"`
}

type valueType struct {
	ID        string `yaml:"id"`
	UnitType  string `yaml:"unitType"`
	Unit      string `yaml:"unit"`
	InputUnit string `yaml:"inputUnit"`
}

type unit struct {
	unitSpec
	factor               *big.Rat
	fromBase, toBase     *unitFormula
	fromSource, toSource string
	render               *template.Template
}

type unitKey struct{ family, id string }

type familyStyle struct {
	orientation                          string
	source                               string
	render                               *template.Template
	input, selectBy, preferred, absolute string
	fromBase, toBase                     string
}

const standardRender = "{{with .Icon}}{{.}} {{end}}{{.Value}} {{.Label}}"

var standardStyle = familyStyle{orientation: "left", source: standardRender, render: template.Must(template.New("unit").Parse(standardRender))}

type unitRegistry struct {
	timeSettings pluginconfig.TimeSettings
	colors       map[string]string
	units        map[unitKey]*unit
	types        map[string]valueType
	styles       map[string]familyStyle
	ranges       map[string][]pluginconfig.UnitRange
}

func (r unitRegistry) clone() unitRegistry {
	next := unitRegistry{
		timeSettings: r.timeSettings,
		colors:       r.colors,
		units:        make(map[unitKey]*unit, len(r.units)),
		types:        make(map[string]valueType, len(r.types)),
		styles:       make(map[string]familyStyle, len(r.styles)),
		ranges:       r.ranges, // Each view resolves these rules against its own overlaid definitions.
	}
	maps.Copy(next.units, r.units)
	maps.Copy(next.types, r.types)
	maps.Copy(next.styles, r.styles)
	return next
}

func (r unitRegistry) style(family string) familyStyle {
	if style, ok := r.styles[family]; ok {
		return style
	}
	return standardStyle
}

// TimestampSettings includes the clock preferences declared by Unit/time.
func (c *Catalog) TimestampSettings() pluginconfig.TimeSettings {
	style := c.units.style("time")
	return c.units.timeSettings.WithDefaults(style.preferred, style.absolute)
}

func checkOrientation(s string) error {
	switch s {
	case "", "left", "center", "right":
		return nil
	}
	return fmt.Errorf("unknown orientation %q (choose left, center or right)", s)
}

func (r unitRegistry) addUnit(s unitSpec) error {
	if s.ID == "" {
		return fmt.Errorf("unit in %q needs an id", s.UnitType)
	}
	// Catalog overlays and view-local units can customize an existing variant.
	// Keep its bounds and conversions when only the presentation changes.
	if previous := r.units[unitKey{s.UnitType, s.ID}]; previous != nil {
		if s.Range == nil {
			s.Range = previous.Range
		}
		if s.Decimals == nil {
			s.Decimals = previous.Decimals
		}
		s.Factor = cmp.Or(s.Factor, previous.Factor)
		s.Label = cmp.Or(s.Label, previous.Label)
		s.Icon = cmp.Or(s.Icon, previous.Icon)
		s.Render = cmp.Or(s.Render, previous.Render)
		s.Orientation = cmp.Or(s.Orientation, previous.Orientation)
		if s.FromBase == "" {
			s.FromBase = previous.FromBase
			s.ToBase = cmp.Or(s.ToBase, previous.ToBase)
		}
	}
	if s.Decimals != nil && (*s.Decimals < 0 || *s.Decimals > pluginconfig.MaxUnitDecimals) {
		return fmt.Errorf("unit %q: decimals must be between 0 and %d", s.ID, pluginconfig.MaxUnitDecimals)
	}
	if err := checkOrientation(s.Orientation); err != nil {
		return fmt.Errorf("unit %q: %w", s.ID, err)
	}
	if s.Label == "" {
		s.Label = s.ID
	}
	u := &unit{unitSpec: s}
	if s.Factor != "" {
		var ok bool
		u.factor, ok = new(big.Rat).SetString(s.Factor)
		if !ok || u.factor.Sign() <= 0 {
			return fmt.Errorf("unit %q needs a positive factor in base units", s.ID)
		}
	}
	style := r.style(s.UnitType)
	u.fromSource, u.toSource = style.fromBase, style.toBase
	if s.FromBase != "" {
		// A different forward conversion cannot inherit the previous inverse.
		u.fromSource, u.toSource = s.FromBase, s.ToBase
	} else if s.ToBase != "" {
		u.toSource = s.ToBase
	}
	if u.fromSource == "" {
		switch {
		case u.factor != nil:
			u.fromSource, u.toSource = "value / factor", cmp.Or(u.toSource, "value * factor")
		case style.input == "timestamp":
			u.fromSource, u.toSource = "value", cmp.Or(u.toSource, "value")
		default:
			return fmt.Errorf("unit %q needs a factor or fromBase formula", s.ID)
		}
	}
	var err error
	u.fromBase, err = compileUnitFormula(u.fromSource, u.factor)
	if err != nil {
		return fmt.Errorf("unit %q fromBase: %w", s.ID, err)
	}
	if u.toSource != "" {
		u.toBase, err = compileUnitFormula(u.toSource, u.factor)
		if err != nil {
			return fmt.Errorf("unit %q toBase: %w", s.ID, err)
		}
	}
	if s.Render != "" {
		var err error
		u.render, err = parseUnitRender(s.ID, s.Render, r.colors)
		if err != nil {
			return err
		}
	}
	r.units[unitKey{s.UnitType, s.ID}] = u
	return nil
}

// A unit file overlays one family. Keep inheritable settings on the family so
// that a user's template or orientation also applies to built-in variants.
func (r unitRegistry) withFamily(name string, spec unitFamilySpec) (unitRegistry, error) {
	if name == "" || name == "text" {
		return r, fmt.Errorf("invalid unit family %q (text is reserved)", name)
	}
	style := r.style(name)
	style.input = cmp.Or(spec.Input, style.input)
	style.selectBy = cmp.Or(spec.SelectBy, style.selectBy)
	style.preferred = cmp.Or(spec.Preferred, style.preferred)
	style.absolute = cmp.Or(spec.Absolute, style.absolute)
	for _, formula := range []struct{ name, expr string }{{"fromBase", spec.FromBase}, {"toBase", spec.ToBase}} {
		if formula.expr != "" {
			if _, err := parseUnitFormula(formula.expr, unitFormulaCompiler{unboundFactor: true}); err != nil {
				return r, fmt.Errorf("unit %s %s: %w", name, formula.name, err)
			}
		}
	}
	if spec.FromBase != "" {
		style.fromBase, style.toBase = spec.FromBase, spec.ToBase
	} else if spec.ToBase != "" {
		style.toBase = spec.ToBase
	}
	if style.input != "" && style.input != "quantity" && style.input != "timestamp" {
		return r, fmt.Errorf("unit %s: unknown input %q", name, style.input)
	}
	if style.selectBy != "" && style.selectBy != "magnitude" && style.selectBy != "value" {
		return r, fmt.Errorf("unit %s: unknown selectBy %q", name, style.selectBy)
	}
	if style.input != "timestamp" && (style.preferred != "" || style.absolute != "") {
		return r, fmt.Errorf("unit %s: preferred and absolute require timestamp input", name)
	}
	if spec.Orientation != "" {
		if err := checkOrientation(spec.Orientation); err != nil {
			return r, err
		}
		style.orientation = spec.Orientation
	}
	if spec.Render != "" {
		render, err := parseUnitRender(name, spec.Render, r.colors)
		if err != nil {
			return r, err
		}
		style.source, style.render = spec.Render, render
	}
	next := r.clone()
	next.styles[name] = style
	t := r.types[name]
	if t.UnitType != name {
		t = valueType{ID: name, UnitType: name}
	}
	if spec.Default != "" {
		t.Unit = spec.Default
	}
	if spec.InputUnit != "" {
		t.InputUnit = spec.InputUnit
	}
	next.types[name] = t
	seen := make(map[string]bool)
	for _, variant := range spec.Types {
		if seen[variant.ID] {
			return r, fmt.Errorf("duplicate unit %q", variant.ID)
		}
		seen[variant.ID] = true
		if err := next.addUnit(unitSpec{variant, name}); err != nil {
			return r, err
		}
	}
	if spec.FromBase != "" || spec.ToBase != "" || spec.Input != "" {
		for key, previous := range r.units {
			if key.family == name && !seen[key.id] {
				if err := next.addUnit(previous.unitSpec); err != nil {
					return r, err
				}
			}
		}
	}
	return next, nil
}

// Views may define additional types scoped to their own columns.
func (r unitRegistry) extend(d definitions) (unitRegistry, error) {
	if len(d.Units) == 0 && len(d.Types) == 0 {
		return r, nil
	}
	next := r.clone()
	unitIDs := make(map[unitKey]bool)
	for _, s := range d.Units {
		key := unitKey{s.UnitType, s.ID}
		if s.UnitType == "" || unitIDs[key] {
			return r, fmt.Errorf("unit %q needs a unique id and a unitType", s.ID)
		}
		unitIDs[key] = true
		// Legacy icons were unit labels. Explicit legacy templates can
		// still refer to the original symbol as .Icon.
		legacyLabel := s.Label == "" && (s.Icon != "" || r.units[key] == nil)
		if legacyLabel {
			if s.Icon == "" {
				s.Icon = s.ID
			}
			s.Label = s.Icon
			if s.Render == "" {
				s.Icon = ""
			}
		}
		if err := next.addUnit(s); err != nil {
			return r, err
		}
		if legacyLabel && s.Render == "" {
			next.units[key].Icon = "" // The legacy icon is already in the label.
		}
	}
	seen := make(map[string]bool)
	for _, t := range d.Types {
		if t.ID == "" || t.ID == "text" || t.UnitType == "" || seen[t.ID] {
			return r, fmt.Errorf("type %q needs a unique id and a unitType (text is reserved)", t.ID)
		}
		seen[t.ID] = true
		next.types[t.ID] = t
	}
	return next, nil
}

// A unit can reference variants declared in another catalog layer.
func (r unitRegistry) validate() error {
	families := make(map[string]bool)
	for _, id := range slices.Sorted(maps.Keys(r.types)) {
		if _, err := r.formatter(id); err != nil {
			return err
		}
		families[r.types[id].UnitType] = true
	}
	for _, family := range slices.Sorted(maps.Keys(r.ranges)) {
		if !families[family] {
			return fmt.Errorf("%w: units.%s: unknown unit family %q", ErrInvalidUnitRanges, family, family)
		}
	}
	return nil
}

type valueFormatter struct {
	family, orientation string
	signed              bool
	timeSettings        *pluginconfig.TimeSettings
	input               *unit
	fallback            *displayRange
	ranges              []displayRange
	// Longest suffix first, so e.g. "GiB" is recognized before "B".
	suffixes []*unit
}

func (r unitRegistry) formatter(typeID string) (*valueFormatter, error) {
	if typeID == "" || typeID == "text" {
		return nil, nil
	}
	t, ok := r.types[typeID]
	if !ok {
		return nil, fmt.Errorf("unknown type %q", typeID)
	}
	if family := r.types[t.UnitType]; family.UnitType == t.UnitType {
		t.Unit = cmp.Or(t.Unit, family.Unit)
		t.InputUnit = cmp.Or(t.InputUnit, family.InputUnit)
	}
	style := r.style(t.UnitType)
	f := &valueFormatter{family: t.UnitType, orientation: style.orientation, signed: style.selectBy == "value"}
	if style.input == "timestamp" {
		if t.InputUnit != "" {
			return nil, fmt.Errorf("type %q: timestamp input does not accept an inputUnit", typeID)
		}
		settings := r.timeSettings.WithDefaults(style.preferred, style.absolute)
		f.timeSettings = &settings
	}
	if t.InputUnit != "" {
		f.input = r.units[unitKey{t.UnitType, t.InputUnit}]
		if f.input == nil {
			return nil, fmt.Errorf("type %q has incompatible inputUnit %q", typeID, t.InputUnit)
		}
		if f.input.toBase == nil {
			return nil, fmt.Errorf("type %q inputUnit %q needs a toBase formula", typeID, t.InputUnit)
		}
	}
	for _, candidate := range r.units {
		if candidate.UnitType == t.UnitType {
			f.suffixes = append(f.suffixes, candidate)
		}
	}
	sort.Slice(f.suffixes, func(i, j int) bool {
		a, b := f.suffixes[i].ID, f.suffixes[j].ID
		if len(a) == len(b) {
			return a < b
		}
		return len(a) > len(b)
	})
	if t.Unit != "" {
		u := r.units[unitKey{t.UnitType, t.Unit}]
		if u == nil {
			return nil, fmt.Errorf("type %q requires a %s unit, got %q", typeID, t.UnitType, t.Unit)
		}
		f.fallback = u.display(style)
	}
	if err := f.setRanges(r, style); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidUnitRanges, err)
	}
	if len(f.ranges) > 0 {
		return f, nil
	}
	if f.fallback == nil {
		for _, u := range f.suffixes {
			if u.factor != nil && u.factor.Cmp(big.NewRat(1, 1)) == 0 {
				if f.fallback != nil {
					return nil, fmt.Errorf("type %q has multiple base units in %q: set a default display unit", typeID, t.UnitType)
				}
				f.fallback = u.display(style)
			}
		}
		if f.fallback == nil {
			return nil, fmt.Errorf("type %q has no ranges or unit of factor 1 in %q: set a default display unit", typeID, t.UnitType)
		}
	}
	f.orientation = f.fallback.unit.Orientation
	return f, nil
}

func (u unit) display(style familyStyle) *displayRange {
	if u.render == nil {
		u.Render, u.render = style.source, style.render
	}
	if u.Orientation == "" {
		u.Orientation = style.orientation
	}
	decimals := -1
	if u.Decimals != nil {
		decimals = *u.Decimals
	}
	return &displayRange{unit: u, decimals: decimals}
}

// A bare threshold is always in base units. Only bare field values use inputUnit.
func (f *valueFormatter) catalogAmount(raw string, input *unit) (*big.Rat, error) {
	s := strings.TrimSpace(raw)
	if n, ok := new(big.Rat).SetString(s); ok {
		if input != nil {
			return input.baseAmount(n)
		}
		return n, nil
	}
	for _, u := range f.suffixes {
		if prefix, found := strings.CutSuffix(s, u.ID); found {
			if n, ok := new(big.Rat).SetString(strings.TrimSpace(prefix)); ok {
				return u.baseAmount(n)
			}
		}
	}
	return nil, nil
}

func (u *unit) baseAmount(n *big.Rat) (*big.Rat, error) {
	if u.toBase == nil {
		return nil, fmt.Errorf("unit %s.%s needs a toBase formula for input", u.UnitType, u.ID)
	}
	v, err := u.toBase.eval(n)
	if err != nil {
		return nil, fmt.Errorf("unit %s.%s toBase: %w", u.UnitType, u.ID, err)
	}
	return v, nil
}

// Scientific notation is already handled by big.Rat. Only SI suffixes need
// Kubernetes parsing, so a rejected exponent cannot be expanded by AsDec.
func kubernetesSuffixAmount(s string) (*big.Rat, bool) {
	if strings.TrimRightFunc(s, unicode.IsLetter) == s {
		return nil, false
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return nil, false
	}
	return new(big.Rat).SetString(q.AsDec().String())
}

func (f *valueFormatter) formatCell(raw string) (displayCell, error) {
	return f.formatCellAt(raw, time.Now())
}

func (f *valueFormatter) formatCellAt(raw string, now time.Time) (displayCell, error) {
	var data renderContext
	var n *big.Rat
	if settings := f.timeSettings; settings != nil {
		stamp, err := pluginconfig.ParseTimestamp(raw, now, settings.Absolute)
		if err != nil {
			return displayCell{}, err
		}
		cell := displayCell{alignment: cellAlignment(f.orientation)}
		if settings.Preferred == "absolute" {
			cell.value = orm.SingleLine(stamp.Absolute)
			return cell, nil
		}
		if settings.Relative.Template != nil {
			var out strings.Builder
			if err := settings.Relative.Execute(&out, stamp); err != nil {
				return cell, fmt.Errorf("time.relative: %w", err)
			}
			cell.value = orm.SingleLine(out.String())
			return cell, nil
		}
		data.Timestamp = stamp
		n = stamp.ElapsedSeconds()
		if f.signed && !stamp.Future {
			n.Neg(n)
		}
	} else {
		var err error
		n, err = f.catalogAmount(raw, f.input)
		if err != nil {
			return displayCell{}, err
		}
		if n == nil {
			var ok bool
			n, ok = kubernetesSuffixAmount(strings.TrimSpace(raw))
			if !ok {
				return displayCell{}, fmt.Errorf("invalid %s quantity %q", f.family, raw)
			}
		}
	}
	level := f.displayUnit(n)
	u := &level.unit
	amount, err := u.fromBase.eval(n)
	if err != nil {
		return displayCell{}, fmt.Errorf("unit %s.%s fromBase: %w", f.family, u.ID, err)
	}
	data.Value, data.Amount = formatAmount(amount, level.decimals), amount
	data.ID, data.Label, data.Icon = u.ID, u.Label, u.Icon
	cell := displayCell{alignment: cellAlignment(u.Orientation)}
	err = data.apply(u.render, &cell)
	return cell, err
}

func formatAmount(n *big.Rat, decimals int) string {
	if decimals >= 0 {
		value := n.FloatString(decimals)
		if strings.HasPrefix(value, "-") && strings.Trim(value[1:], "0.") == "" {
			return value[1:]
		}
		return value
	}
	value := n.FloatString(6)
	value = strings.TrimRight(strings.TrimRight(value, "0"), ".")
	if (value == "0" || value == "-0") && n.Sign() != 0 {
		value = new(big.Float).SetRat(n).Text('g', 6)
	}
	return value
}
