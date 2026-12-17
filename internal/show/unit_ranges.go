package show

import (
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
)

type displayRange struct {
	from, to         *big.Rat
	fromText, toText string
	unit             unit
	decimals         int
}

func (f *valueFormatter) setRanges(r unitRegistry, style familyStyle) error {
	rules, override := r.ranges[f.family]
	if !override {
		for _, u := range f.suffixes {
			if u.Range != nil {
				if err := f.addRange(u.display(style), *u.Range); err != nil {
					return err
				}
			}
		}
		// Catalog types are independently named and may come from different files.
		slices.SortFunc(f.ranges, func(a, b displayRange) int { return compareBounds(a.from, b.from) })
		return f.finishRanges(false)
	}
	if len(rules) == 0 {
		return fmt.Errorf("units.%s: expected at least one range", f.family)
	}
	for i, rule := range rules {
		if rule.From == "" && (!f.signed || i != 0) {
			return fmt.Errorf("units.%s[%d].from: an open lower bound requires the first range of a signed family", f.family, i)
		}
		u := r.units[unitKey{f.family, rule.Unit}]
		if u == nil {
			return fmt.Errorf("units.%s[%d].unit: unknown %s unit %q", f.family, i, f.family, rule.Unit)
		}
		level := u.display(style)
		level.decimals = rule.Decimals
		if err := f.addRange(level, unitInterval{From: rule.From, To: rule.To}); err != nil {
			return err
		}
	}
	// Profile lists historically use increasing thresholds starting at zero.
	return f.finishRanges(true)
}

func compareBounds(a, b *big.Rat) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	default:
		return a.Cmp(b)
	}
}

func (f *valueFormatter) addRange(level *displayRange, interval unitInterval) error {
	if !f.signed && interval.From == "" {
		interval.From = "0"
	}
	bound := func(field, raw string) (*big.Rat, error) {
		if raw == "" {
			return nil, nil
		}
		n, err := f.catalogAmount(raw, nil)
		if err != nil {
			return nil, fmt.Errorf("units.%s.%s.range.%s: %w", f.family, level.unit.ID, field, err)
		}
		if n == nil || !f.signed && n.Sign() < 0 {
			return nil, fmt.Errorf("units.%s.%s.range.%s: invalid bound %q for this family", f.family, level.unit.ID, field, raw)
		}
		return n, nil
	}
	var err error
	if level.from, err = bound("from", interval.From); err != nil {
		return err
	}
	if level.to, err = bound("to", interval.To); err != nil {
		return err
	}
	if level.to != nil && compareBounds(level.from, level.to) >= 0 {
		return fmt.Errorf("units.%s.%s.range: to must be greater than from", f.family, level.unit.ID)
	}
	level.fromText, level.toText = interval.From, interval.To
	f.ranges = append(f.ranges, *level)
	return nil
}

func (f *valueFormatter) finishRanges(profile bool) error {
	for i := range f.ranges {
		current := &f.ranges[i]
		switch {
		case i == 0 && !f.signed && current.from.Sign() > 0 && (profile || f.fallback == nil):
			return fmt.Errorf("units.%s: first range must start at zero", f.family)
		case i == 0 && f.signed && current.from != nil && f.fallback == nil:
			return fmt.Errorf("units.%s: use an open lower bound or a default unit below the first range", f.family)
		case i+1 == len(f.ranges):
			if current.to != nil && f.fallback == nil {
				return fmt.Errorf("units.%s: last range needs an open upper bound or a default unit", f.family)
			}
		}
		if i+1 == len(f.ranges) {
			continue
		}
		next := &f.ranges[i+1]
		if compareBounds(current.from, next.from) >= 0 {
			return fmt.Errorf("units.%s: thresholds must be strictly increasing (%s and %s)", f.family, current.unit.ID, next.unit.ID)
		}
		if current.to == nil {
			current.to, current.toText = next.from, next.fromText
			continue
		}
		switch current.to.Cmp(next.from) {
		case 1:
			return fmt.Errorf("units.%s: ranges for %s and %s overlap", f.family, current.unit.ID, next.unit.ID)
		case -1:
			if f.fallback == nil {
				return fmt.Errorf("units.%s: gap between %s and %s requires a default unit", f.family, current.unit.ID, next.unit.ID)
			}
		}
	}
	return nil
}

func (f *valueFormatter) displayUnit(n *big.Rat) *displayRange {
	match := n
	if !f.signed {
		match = new(big.Rat).Abs(n)
	}
	i := sort.Search(len(f.ranges), func(i int) bool {
		return compareBounds(f.ranges[i].from, match) > 0
	})
	if i > 0 {
		level := &f.ranges[i-1]
		if level.to == nil || match.Cmp(level.to) < 0 {
			return level
		}
	}
	return f.fallback
}

// UnitRangeInfo describes the conversions and selection boundaries of a loaded family.
type UnitRangeInfo struct {
	Family, From, To, Unit, Factor, FromBase, ToBase string
	Decimals                                         int
}

func (c *Catalog) UnitRanges() ([]UnitRangeInfo, error) {
	var rows []UnitRangeInfo
	for _, family := range slices.Sorted(maps.Keys(c.units.styles)) {
		f, err := c.units.formatter(family)
		if err != nil {
			return nil, err
		}
		for _, level := range f.ranges {
			rows = append(rows, level.info(family, level.fromText, level.toText))
		}
		if f.fallback != nil && f.needsFallback() {
			rows = append(rows, f.fallback.info(family, "default", ""))
		}
	}
	return rows, nil
}

func (f *valueFormatter) needsFallback() bool {
	if len(f.ranges) == 0 {
		return true
	}
	first := f.ranges[0].from
	if first != nil && (f.signed || first.Sign() > 0) {
		return true
	}
	for i, level := range f.ranges {
		if level.to != nil && (i+1 == len(f.ranges) || level.to.Cmp(f.ranges[i+1].from) < 0) {
			return true
		}
	}
	return false
}

func (level displayRange) info(family, from, to string) UnitRangeInfo {
	u := level.unit
	return UnitRangeInfo{Family: family, From: from, To: to, Unit: u.ID, Factor: u.Factor, FromBase: u.fromSource, ToBase: u.toSource, Decimals: level.decimals}
}
