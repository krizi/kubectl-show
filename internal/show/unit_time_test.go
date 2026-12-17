package show

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestTimestampFormats(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatal(err)
	}
	// This local calendar day is 25 hours long.
	now := time.Date(2026, 10, 25, 23, 45, 0, 0, zone)
	c, err := testCatalogWithSettings("", false, pluginconfig.Config{Time: pluginconfig.TimeSettings{Preferred: "relative", Absolute: "02.01.2006 15:04"}})
	if err != nil {
		t.Fatal(err)
	}
	relative, err := c.units.formatter("time")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ raw, want string }{
		{"2026-10-25T22:44:00.000000001Z", "jetzt"},
		{"2026-10-25T22:44:00Z", "vor 1 min"},
		{"2026-10-25T22:45:59.999999999Z", "jetzt"},
		{"2026-10-25T22:46:00Z", "in 1 min"},
		{"2026-10-25T21:45:00.000000001Z", "vor 59 min"},
		{"2026-10-25T22:42:00Z", "vor 3 min"},
		{"2026-10-25T22:48:00Z", "in 3 min"},
		{"2026-10-25T23:15:00Z", "in 30 min"},
		{"2026-10-25T21:45:00Z", "heute um 22:45"},
		{"2026-10-25T13:26:00+01:00", "heute um 13:26"},
		{"2026-10-24T22:30:00Z", "heute um 00:30"},
		{"2026-10-24T08:34:00Z", "gestern um 10:34"},
		{"2026-10-26T06:05:00Z", "morgen um 07:05"},
		{"2020-12-31T23:30:00Z", "01.01.2021 00:30"},
	} {
		if got, err := relative.formatCellAt(tc.raw, now); err != nil || got.value != tc.want {
			t.Errorf("%s: got %q (%v), want %q", tc.raw, got.value, err, tc.want)
		}
	}
	c.units.timeSettings = pluginconfig.TimeSettings{}
	absolute, err := c.units.formatter("time")
	if err != nil {
		t.Fatal(err)
	}
	got, err := absolute.formatCellAt("2026-10-25T07:03:04.123456789-04:00", now)
	if err != nil || got.value != "2026-10-25T12:03:04.123456789+01:00" {
		t.Errorf("absolute timestamp: %q, %v", got.value, err)
	}
	if _, err := relative.formatCellAt("30m", now); err == nil {
		t.Error("accepted a duration as a timestamp")
	}
}

func TestSignedTimestampIntervals(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "schedule.yaml", "Unit", "schedule", `input: timestamp
selectBy: value
preferred: relative
types:
  - id: before
    range:
      to: 0
    render: past
  - id: after
    range:
      from: 0
    render: present or future
`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.units.formatter("schedule")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for delta, want := range map[time.Duration]string{-time.Nanosecond: "past", 0: "present or future", time.Nanosecond: "present or future"} {
		got, err := f.formatCellAt(now.Add(delta).Format(time.RFC3339Nano), now)
		if err != nil || got.value != want {
			t.Errorf("%s from now: got %q (%v), want %q", delta, got.value, err, want)
		}
	}
}
