package pluginconfig

import (
	"cmp"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"text/template"
	"time"
)

type TimeSettings struct {
	Preferred string       `yaml:"preferred"`
	Absolute  string       `yaml:"absolute"`
	Relative  TimeTemplate `yaml:"relative"`
}

// TimeTemplate is a YAML scalar compiled once when the profile is read.
type TimeTemplate struct {
	*template.Template
	source string
}

func (t *TimeTemplate) UnmarshalText(text []byte) error {
	source := string(text)
	parsed, err := template.New("time.relative").Option("missingkey=error").Parse(source)
	if err != nil {
		return fmt.Errorf("time.relative: %w", err)
	}
	*t = TimeTemplate{parsed, source}
	return nil
}

func (t TimeTemplate) String() string {
	if t.source == "" {
		return "unit ranges"
	}
	return strconv.Quote(t.source)
}

func (t TimeSettings) WithDefaults(preferred, layout string) TimeSettings {
	t.Preferred = cmp.Or(t.Preferred, preferred, "absolute")
	t.Absolute = cmp.Or(t.Absolute, layout, time.RFC3339Nano)
	return t
}

// Timestamp provides both elapsed time for range selection and local dates for templates.
type Timestamp struct {
	Time                   time.Time
	Absolute               string
	Seconds, Minutes, Days int64
	Future                 bool
	nanos                  int64
}

func ParseTimestamp(raw string, now time.Time, layout string) (Timestamp, error) {
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return Timestamp{}, fmt.Errorf("expected an RFC3339 timestamp, got %q", raw)
	}
	at = at.In(now.Location())
	return timestamp(at, now, layout), nil
}

func timestamp(at, now time.Time, layout string) Timestamp {
	earlier, later := at, now
	future := at.After(now)
	if future {
		earlier, later = now, at
	}
	// Unix seconds cover the full timestamp range, including dates centuries apart.
	seconds := later.Unix() - earlier.Unix()
	nanos := int64(later.Nanosecond() - earlier.Nanosecond())
	if nanos < 0 {
		seconds--
		nanos += 1_000_000_000
	}
	return Timestamp{
		Time: at, Absolute: at.Format(layout), Future: future,
		Seconds: seconds, Minutes: seconds / 60, nanos: nanos,
		Days: calendarDay(at) - calendarDay(now),
	}
}

func (t Timestamp) ElapsedSeconds() *big.Rat {
	return new(big.Rat).Add(big.NewRat(t.Seconds, 1), big.NewRat(t.nanos, 1_000_000_000))
}

// UTC midnights count local calendar dates independently of daylight-saving changes.
func calendarDay(t time.Time) int64 {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

func (t TimeSettings) validate() error {
	if t.Relative.Template == nil {
		return nil
	}
	t = t.WithDefaults("", "")
	now := time.Date(2006, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, offset := range []time.Duration{0, -3 * time.Minute, 3 * time.Minute, -2 * time.Hour, 2 * time.Hour, -24 * time.Hour, 24 * time.Hour, -7 * 24 * time.Hour, 7 * 24 * time.Hour} {
		at := now.Add(offset)
		if err := t.Relative.Execute(io.Discard, timestamp(at, now, t.Absolute)); err != nil {
			return fmt.Errorf("time.relative: %w", err)
		}
	}
	return nil
}
