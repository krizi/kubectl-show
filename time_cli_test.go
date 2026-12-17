package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestSortByTimestampUsesTheInstant(t *testing.T) {
	f := newAPIFixture(t)
	const objects = `apiVersion: v1
kind: PodList
items:
  - {metadata: {name: fraction}, status: {startTime: '2026-01-02T12:00:00.1Z'}}
  - {metadata: {name: same-a}, status: {startTime: '2026-01-02T13:00:00+01:00'}}
  - {metadata: {name: latest}, status: {startTime: '2026-01-02T07:30:00-05:00'}}
  - {metadata: {name: earliest}, status: {startTime: '2026-01-02T14:30:00+03:00'}}
  - {metadata: {name: same-b}, status: {startTime: '2026-01-02T12:00:00Z'}}
`
	out := f.success(objects, "pod", "--offline", "-f", "-", "--view", "name", "--sort-by", ".status.startTime")
	testutil.CheckRows(t, out, "NAMESPACE NAME\ndefault earliest\ndefault same-a\ndefault same-b\ndefault fraction\ndefault latest")
}

func TestConfigValidateRelativeTemplateFields(t *testing.T) {
	f := newAPIFixture(t)
	for _, body := range []string{"{{.Duration}}", "{{if eq .Days -1}}{{.Duration}}{{end}}", "{{if .Future}}{{.Duration}}{{end}}"} {
		path := testutil.WriteManifest(t, t.TempDir(), "profile.yaml", "ClientConfig", "clock", "time: {relative: '"+body+"'}")
		code, _, diagnostic := f.run("", "config", "validate", path)
		if code == 0 || !strings.Contains(diagnostic, "time.relative") || !strings.Contains(diagnostic, "Duration") {
			t.Fatalf("invalid relative template: exit %d, %s", code, diagnostic)
		}
	}
}

func TestCLITimeFormatsAcrossViewsAndQuery(t *testing.T) {
	f := newAPIFixture(t)
	profile := testutil.WriteManifest(t, t.TempDir(), "profile.yaml", "ClientConfig", "clock", `time:
  preferred: relative
  absolute: '2006'
  relative: 'Jahr {{.Time.Format "2006"}}'`)
	const objects = `apiVersion: v1
kind: Pod
metadata: {name: web, namespace: demo, creationTimestamp: '2020-05-16T10:00:00Z'}
status: {startTime: 2021-05-16T10:00:00Z}
spec:
  containers:
    - name: app
      envFrom: [{configMapRef: {name: settings}}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: settings, namespace: demo, creationTimestamp: '2019-05-16T10:00:00Z'}
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata: {name: token, namespace: demo}
spec: {refreshInterval: 30m}
status: {refreshTime: '2022-05-16T10:00:00Z'}
`
	base := []string{"--config", profile, "--offline", "-f", "-"}
	for _, tc := range []struct {
		args []string
		rows string
	}{
		{[]string{"pods", "--column", "start"}, "NAMESPACE NAME START\ndemo web Jahr 2021"},
		{[]string{"pods", "--column", "start", "--time-format", "absolute"}, "NAMESPACE NAME START\ndemo web 2021"},
		{[]string{"externalsecrets", "--column", "interval,last-sync"}, "NAMESPACE NAME INTERVAL LAST-SYNC\ndemo token 30m Jahr 2022"},
		{[]string{"pods", "--query", "pods -> configmaps", "--column", "created"}, "NAMESPACE NAME CREATED\ndemo Pod/web Jahr 2020\n└── ConfigMap/settings Jahr 2019"},
	} {
		testutil.CheckRows(t, f.success(objects, append(base, tc.args...)...), tc.rows)
	}
	// A user's view uses the same formatter even when it has its own unit definitions.
	testutil.WriteView(t, f.views, "local.yaml", "v1", "Pod", "clock", `types: [{id: instant, unitType: time}]
columns: [{header: WHEN, path: .status.startTime, type: instant, render: '[{{.Value}}]'}]`)
	out := f.success(objects, append(base, "pods", "--view", "clock")...)
	testutil.CheckRows(t, out, "NAMESPACE NAME WHEN\ndemo web [Jahr 2021]")

	defaultMode := testutil.WriteManifest(t, t.TempDir(), "default.yaml", "ClientConfig", "clock",
		`time: {absolute: '2006', relative: 'rel {{.Absolute}}'}`)
	out = f.success(objects, "--time-format", "relative", "pod", "--offline", "-f", "-", "--config", defaultMode, "--column", "start")
	testutil.CheckRows(t, out, "NAMESPACE NAME START\ndemo web rel 2021")

	for _, value := range []string{"", "short"} {
		code, _, diagnostic := f.run("", "pods", "--time-format="+value)
		if code == 0 || !strings.Contains(diagnostic, "--time-format") {
			t.Errorf("invalid mode %q: code %d, stderr %q", value, code, diagnostic)
		}
	}
}
