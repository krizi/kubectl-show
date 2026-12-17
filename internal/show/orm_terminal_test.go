package show

import (
	"testing"
	"time"

	"github.com/krizi/kubectl-orm/internal/pluginconfig"
)

func TestORMTerminalUsesOutputTimeForEveryRow(t *testing.T) {
	clock := pluginconfig.TimeSettings{Preferred: "relative"}
	if err := clock.Relative.UnmarshalText([]byte(`{{if .Future}}+{{else}}-{{end}}{{.Minutes}}`)); err != nil {
		t.Fatal(err)
	}
	catalog, err := testCatalogWithSettings("", false, pluginconfig.Config{Time: clock})
	if err != nil {
		t.Fatal(err)
	}
	layout := &viewTerminal{Columns: []terminalColumn{{Header: "TIME", Field: "at", Type: "time"}}}
	output, err := layout.bind([]string{"at"}, catalog.units)
	if err != nil {
		t.Fatal(err)
	}
	output.now = time.Date(2001, time.January, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ at, want string }{
		{"2001-01-01T11:58:00Z", "-2"}, {"2001-01-01T12:03:00Z", "+3"},
	} {
		cells, err := output.cells([]any{tc.at})
		if err != nil || cells[0].value != tc.want {
			t.Fatalf("format %s: %v %v, want %s", tc.at, cells, err, tc.want)
		}
	}
}
