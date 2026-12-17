package show

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
)

func TestUnitRenderRejectsUnknownRootFieldsAcrossBranches(t *testing.T) {
	for _, expr := range []string{`{{if .Future}}{{template "missing" .}}{{end}}`, `{{template "missing" .Time}}`} {
		if _, err := parseUnitRender("time", expr, nil); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("expected an undefined template diagnostic, got %v", err)
		}
	}
	for name, source := range map[string]string{
		"future":          "{{if .Future}}{{.Misspelled}}{{else}}past{{end}}",
		"else":            "{{if .Future}}future{{else}}{{$.Misspelled}}{{end}}",
		"condition":       "{{if eq .Misspelled 1}}yes{{end}}",
		"with root":       "{{with (.)}}{{.Misspelled}}{{end}}",
		"with other dot":  "{{with .Time}}{{$.Misspelled}}{{end}}",
		"with else":       "{{with .Resource}}{{.custom}}{{else}}{{.Misspelled}}{{end}}",
		"range root":      "{{range .Resource.items}}{{($).Misspelled}}{{end}}",
		"range else":      "{{range .Resource.items}}{{.custom}}{{else}}{{.Misspelled}}{{end}}",
		"template input":  "{{define \"entry\"}}{{.}}{{end}}{{template \"entry\" .Misspelled}}",
		"template root":   "{{define \"entry\"}}{{.Misspelled}}{{end}}{{template \"entry\" .}}",
		"template dollar": "{{define \"entry\"}}{{$.Misspelled}}{{end}}{{with .Time}}{{template \"entry\" $}}{{end}}",
		"nested method":   "{{if .Future}}{{printf \"%s\" (.Misspelled \"argument\")}}{{end}}",
		"root alias":      "{{$self := .}}{{with .Resource}}{{$self.Misspelled}}{{end}}",
		"scoped dollar":   "{{with .Resource}}{{$ := .}}{{$.custom}}{{end}}{{$.Misspelled}}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseUnitRender("time", source, nil); err == nil || !strings.Contains(err.Error(), "Misspelled") {
				t.Fatalf("expected unknown unit field in %q, got %v", source, err)
			}
		})
	}
	if _, err := parseUnitRender("time", "{{.category}}", nil); err == nil || !strings.Contains(err.Error(), "category") {
		t.Fatalf("unexported field accepted: %v", err)
	}
}

func TestUnitRenderPermitsChangedDotAndNamedTemplateData(t *testing.T) {
	at := time.Date(2026, 1, 3, 14, 15, 0, 0, time.UTC)
	data := renderContext{
		Timestamp: pluginconfig.Timestamp{Time: at, Days: 1},
		ID:        "seconds",
		Value:     "3",
		Amount:    big.NewRat(3, 1),
		Resource:  map[string]any{"custom": "outer", "items": []any{map[string]any{"custom": "inner"}}},
	}
	for _, tc := range []struct{ name, source, want string }{
		{"fields and methods", "{{.Amount.FloatString 1}} {{.Time.Format \"15:04\"}} {{.Color \"good\" .ID}}", "3.0 14:15 seconds"},
		{"with", "{{with .Time}}{{.Format \"15:04\"}} {{$.Value}}{{end}}", "14:15 3"},
		{"range", "{{range .Resource.items}}{{.custom}} {{$.ID}}{{end}}", "inner seconds"},
		{"named map", "{{define \"entry\"}}{{.custom}}/{{$.custom}}{{end}}{{template \"entry\" .Resource}}", "outer/outer"},
		{"named root", "{{define \"entry\"}}{{$.Days}}{{end}}{{with .Resource}}{{template \"entry\" $}}{{end}}", "1"},
		{"rebound dollar", "{{$ := .Resource}}{{$.custom}} {{.ID}}", "outer seconds"},
		{"conditional assignment", "{{$v := .}}{{if .Resource}}{{$v = .Resource}}{{end}}{{$v.custom}}", "outer"},
		{"range variable", "{{range $ := .Resource.items}}{{$.custom}}{{end}}{{$.Value}}", "inner3"},
		{"recursive", "{{define \"entry\"}}{{if .Future}}{{template \"entry\" .}}{{else}}{{.ID}}{{end}}{{end}}{{template \"entry\" .}}", "seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			render, err := parseUnitRender("time", tc.source, map[string]string{"good": "green"})
			if err != nil {
				t.Fatal(err)
			}
			var cell displayCell
			if err := data.apply(render, &cell); err != nil || cell.value != tc.want {
				t.Fatalf("rendered %q, want %q, err %v", cell.value, tc.want, err)
			}
		})
	}
}

func TestUnitFamilyAndVariantRejectInvalidRender(t *testing.T) {
	const bad = "{{if .Future}}{{.Misspelled}}{{else}}past{{end}}"
	for _, spec := range []unitFamilySpec{
		{Input: "timestamp", Render: bad},
		{Input: "timestamp", Types: []unitVariant{{ID: "clock", Render: bad}}},
	} {
		if _, err := (unitRegistry{}).withFamily("time", spec); err == nil || !strings.Contains(err.Error(), "Misspelled") {
			t.Fatalf("catalog accepted invalid unit render: %v", err)
		}
	}
	if _, err := parseRender("resource", bad, nil); err != nil {
		t.Fatalf("resource renderer changed: %v", err)
	}
}
