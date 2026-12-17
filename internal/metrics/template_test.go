package metrics

import (
	"errors"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
)

func TestTemplateQuotesInterpolatedValues(t *testing.T) {
	pod := map[string]any{"metadata": map[string]any{"namespace": "demo", "name": "web"}}
	row := map[string]any{"name": "quoted\"\\\n", "cores": int64(2)}
	tmpl, err := CompileTemplate(`max(sample{namespace={{.Resource.metadata.namespace}},pod!={{.Resource.metadata.name}},container=~{{.Row.name}}}) / {{.Row.cores}}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tmpl.Render(pod, row, nil)
	want := `max(sample{namespace="demo",pod!="web",container=~"quoted\"\\\n"}) / 2`
	if err != nil || got != want {
		t.Fatalf("Render() = %q, %v; want %q", got, err, want)
	}
}

func TestTemplateLimitsExpressionWhileRendering(t *testing.T) {
	tmpl, err := CompileTemplate(`{{range .Relations.pods}}{{.name}}{{end}}`)
	if err != nil {
		t.Fatal(err)
	}
	name := map[string]any{"name": strings.Repeat("a", 1022)}
	var pods []map[string]any
	for i := 0; i < prometheus.MaxExpressionBytes/1024; i++ {
		pods = append(pods, name)
	}
	got, err := tmpl.Render(nil, nil, map[string][]map[string]any{"pods": pods})
	if err != nil || len(got) != prometheus.MaxExpressionBytes {
		t.Fatalf("boundary: rendered %d bytes, error %v", len(got), err)
	}
	// An invalid field after the limit also checks that rendering stops early.
	pods = append(pods, name, map[string]any{"name": []any{"invalid"}})
	got, err = tmpl.Render(nil, nil, map[string][]map[string]any{"pods": pods})
	if !errors.Is(err, errExpressionTooLong) || got != "" {
		t.Fatalf("oversized range: rendered %d bytes, error %v", len(got), err)
	}
	got, err = tmpl.Render(nil, nil, map[string][]map[string]any{"pods": {{"name": strings.Repeat("x", prometheus.MaxExpressionBytes)}}})
	if !errors.Is(err, errExpressionTooLong) || got != "" {
		t.Fatalf("oversized literal: rendered %d bytes, error %v", len(got), err)
	}
}

func TestTemplateConditionsAndRelationsUseOriginalValues(t *testing.T) {
	src := `{{define "selector"}}sample{pod={{.metadata.name}}}{{end}}
{{if eq .Resource.kind "StatefulSet"}}{{range $i, $p := .Relations.pods}}{{if $i}} or {{end}}{{template "selector" $p}}{{end}}{{end}}`
	tmpl, err := CompileTemplate(src)
	if err != nil {
		t.Fatal(err)
	}
	relations := map[string][]map[string]any{"pods": {
		{"metadata": map[string]any{"name": "app-0"}},
		{"metadata": map[string]any{"name": "app-1"}},
	}}
	workload := map[string]any{"kind": "StatefulSet"}
	got, err := tmpl.Render(workload, nil, relations)
	if err != nil || got != `sample{pod="app-0"} or sample{pod="app-1"}` {
		t.Fatalf("range over pods = %q, %v", got, err)
	}
	got, err = tmpl.Render(workload, nil, nil)
	if err != nil || got != "" {
		t.Fatalf("missing relation = %q, %v", got, err)
	}
}

func TestTemplateGuardsMissingValuesAndReportsMalformedInput(t *testing.T) {
	for _, src := range []string{" ", "{{with}}"} {
		if _, err := CompileTemplate(src); err == nil {
			t.Errorf("CompileTemplate(%q) succeeded", src)
		}
	}
	for _, tc := range []struct{ src, want, errPart string }{
		{`{{with .Resource.metadata.missing}}sample{v={{.}}}{{end}}`, "", ""},
		{`sample{v={{.Resource.metadata.missing}}}`, "", "missing"},
		{`sample{v={{.Resource.metadata}}}`, "", "literal"},
		{`{{$x := .Resource.metadata.name}}{{if eq $x "app"}}sample{v={{$x}}}{{end}}`, `sample{v="app"}`, ""},
	} {
		tmpl, err := CompileTemplate(tc.src)
		if err != nil {
			t.Fatal(err)
		}
		got, err := tmpl.Render(map[string]any{"metadata": map[string]any{"name": "app"}}, nil, nil)
		if tc.errPart != "" {
			if err == nil || !strings.Contains(err.Error(), tc.errPart) {
				t.Errorf("%s: got %v", tc.src, err)
			}
		} else if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.src, got, err, tc.want)
		}
	}
}
