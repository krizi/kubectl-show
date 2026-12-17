package show

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kjson "sigs.k8s.io/json"
)

const examplePod = `{
  "kind":"Pod","metadata":{"name":"web","namespace":"demo"},
  "spec":{
    "nodeName":"worker","volumes":[{"name":"shared"}],
    "containers":[
      {"name":"app","image":"app:1","resources":{"requests":{"cpu":"100m"}},
       "volumeMounts":[{"name":"shared","mountPath":"/a"},{"name":"shared","mountPath":"/b"}]},
      {"name":"sidecar","image":"logs:2","resources":{"requests":{"memory":"32Mi"}}},
      {"name":"pending"}
    ]
  },
  "status":{"phase":"Running","containerStatuses":[{"name":"sidecar","restartCount":3},{"name":"app","restartCount":0}]}
}`

func compileSpec(t *testing.T, columns []columnSpec) *tableView {
	t.Helper()
	view := newTableView()
	if err := view.addColumns(columns, unitRegistry{}); err != nil {
		t.Fatal(err)
	}
	return view
}

func plainTreeRows(n *treeNode) [][]string {
	var rows []tableRow
	n.appendRows(&rows)
	values := make([][]string, len(rows))
	for i, row := range rows {
		values[i] = make([]string, len(row))
		for j, cell := range row {
			values[i][j] = cell.value
		}
	}
	return values
}

func renderFixture(w io.Writer, view *tableView, input string, options tableOptions) error {
	out := tableOutput{out: w, options: options}
	decoder := kjson.NewDecoderCaseSensitivePreserveInts(strings.NewReader(input))
	for {
		var obj map[string]any
		err := decoder.Decode(&obj)
		if errors.Is(err, io.EOF) {
			return out.flush(context.Background())
		}
		if err != nil {
			return err
		}
		if items, ok := obj["items"].([]any); ok && strings.HasSuffix(obj["kind"].(string), "List") {
			for _, v := range items {
				item := v.(map[string]any)
				if item["kind"] == nil {
					item["kind"] = strings.TrimSuffix(obj["kind"].(string), "List")
				}
				if err := out.add(context.Background(), view, &unstructured.Unstructured{Object: item}, ""); err != nil {
					return err
				}
			}
		} else {
			event, _ := obj["type"].(string)
			if body, ok := obj["object"].(map[string]any); ok && event != "" {
				obj = body
			}
			if err := out.add(context.Background(), view, &unstructured.Unstructured{Object: obj}, event); err != nil {
				return err
			}
		}
		if err := out.flush(context.Background()); err != nil {
			return err
		}
	}
}

func renderSpec(t *testing.T, spec []columnSpec, input string) string {
	t.Helper()
	var out strings.Builder
	if err := renderFixture(&out, compileSpec(t, spec), input, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func renderPod(t *testing.T, input string, names ...string) string {
	t.Helper()
	views, err := layoutCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	view, err := views.table([]string{"pod"}, names)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := renderFixture(&out, view, input, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestTableJoinsPodViewsAtTheirOwners(t *testing.T) {
	got := renderPod(t, examplePod, "status", "containers", "resources", "mount", "volume")
	testutil.CheckRows(t, got, `NAMESPACE NAME STATUS RESTARTS START CPU-REQ MEMORY-REQ MOUNTPATH
demo web Running <none>
├── Container app 0 100 mCPU <none>
│ ├── Mount shared /a
│ └── Mount shared /b
├── Container sidecar 3 <none> 32.0 MiB
├── Container pending <none> <none> <none>
└── Volume shared`)
}

func TestContainerRowsOnlyWhenSelected(t *testing.T) {
	testutil.CheckRows(t, renderPod(t, examplePod, "name", "node"), "NAMESPACE NAME NODE HOSTIP\ndemo web worker <none>")
	testutil.CheckRows(t, renderPod(t, examplePod, "containers"), "NAMESPACE NAME\ndemo web\n├── Container app\n├── Container sidecar\n└── Container pending")
}

func TestRequestsInAlignedColumns(t *testing.T) {
	got := renderPod(t, examplePod, "resources")
	header, rows, _ := strings.Cut(got, "\n")
	wantHeader := "NAMESPACE  NAME" + strings.Repeat(" ", 19) + "CPU-REQ   MEMORY-REQ"
	if header != wantHeader {
		t.Fatalf("header %q, want %q", header, wantHeader)
	}
	want := `demo       web
           ├── Container app      100 mCPU      <none>
           ├── Container sidecar    <none>    32.0 MiB
           └── Container pending    <none>      <none>
`
	if rows != want {
		t.Fatalf("got:\n%s\nwant:\n%s", rows, want)
	}
}

func TestUnitOrientationAlignsRenderedDisplayCells(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "unit/gauge.yaml", "Unit", "gauge", `default: start
render: '{{.Icon}}{{.Value}}'
types:
  - {id: start, factor: 1, icon: '👩‍💻', orientation: left}
  - {id: middle, factor: 10, icon: '⚙️', orientation: center}
  - {id: end, factor: 100, icon: 界, orientation: right}`)
	testutil.WriteView(t, dir, "resource/readings.yaml", "*", "*", "readings", `columns:
  - {header: READING, path: .size, type: gauge}
  - {header: LASTCOL, path: .size, type: gauge}`)
	c, err := catalogWithRangeYAML(t, dir, `  gauge:
    - {from: 0, unit: start, decimals: 0}
    - {from: 10, unit: middle, decimals: 0}
    - {from: 100, unit: end, decimals: 0}
`)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table(nil, []string{"readings"})
	if err != nil {
		t.Fatal(err)
	}
	input := `{"kind":"GaugeList","items":[
 {"metadata":{"namespace":"n","name":"w"},"size":2},
 {"metadata":{"namespace":"n","name":"x"},"size":30},
 {"metadata":{"namespace":"n","name":"y"},"size":200},
 {"metadata":{"namespace":"n","name":"z"},"size":1234567800}]}`
	var out strings.Builder
	if err := renderFixture(&out, v, input, tableOptions{noHeaders: true}); err != nil {
		t.Fatal(err)
	}
	// The same columns use left, center and right alignment for different rows.
	// Each icon occupies two terminal cells.
	want := "n          w     👩‍💻2         👩‍💻2\n" +
		"n          x         ⚙️3         ⚙️3\n" +
		"n          y            界2         界2\n" +
		"n          z     界12345678  界12345678\n"
	if out.String() != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out.String(), want)
	}
}

func TestLastColumnChangesAlignmentBetweenViews(t *testing.T) {
	dir := t.TempDir()
	orientations := []string{"left", "center", "right"}
	for _, orientation := range orientations {
		testutil.WriteManifest(t, dir, "unit/"+orientation+".yaml", "Unit", orientation, "render: '{{.Value}}'\norientation: "+orientation+"\ntypes: [{id: score, factor: 1}]")
		testutil.WriteView(t, dir, "resource/"+orientation+".yaml", "*", "*", orientation, "columns: [{header: READING, path: .count, type: "+orientation+"}]")
	}
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	out := tableOutput{out: &buf, options: tableOptions{noHeaders: true}}
	for _, orientation := range orientations {
		view, err := c.table(nil, []string{orientation})
		if err != nil {
			t.Fatal(err)
		}
		if err := out.add(context.Background(), view, &unstructured.Unstructured{Object: map[string]any{"kind": "Sample", "count": 2}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	const prefix = "-          -     "
	want := prefix + "2\n" + prefix + "   2\n" + prefix + "      2\n"
	if buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}
}

func TestNestedTreeKeepsEachLabelAndValueOnOneRow(t *testing.T) {
	input := `{"kind":"Example","metadata":{"name":"rack"},"groups":[{"name":"only","bins":[
		{"name":"left","items":[{"name":"same","v":1},{"name":"same","v":2}]},
		{"name":"right","items":[{"name":"one\ntwo","v":3}]}
	]}]}`
	got := renderSpec(t, []columnSpec{{Header: "V", Path: `.groups[*].bins[*].items[*].v`}}, input)
	want := `NAMESPACE  NAME                          V
-          rack
           └── groups only
               ├── bins left
               │   ├── items same        1
               │   └── items same        2
               └── bins right
                   └── items "one\ntwo"  3
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestTableSeparatesListItemsAndWatchEvents(t *testing.T) {
	input := `{"kind":"PodList","items":[
	  {"metadata":{"namespace":"dev","name":"web"},"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"10m"}}}]}},
	  {"metadata":{"namespace":"prod","name":"web"},"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"80m"}}}]}}]}
	  {"kind":"List","items":[]}
	  {"type":"MODIFIED","object":{"kind":"Pod","metadata":{"namespace":"dev","name":"web"},"spec":{"containers":[{"name":"app"}]}}}`
	got := renderPod(t, input, "resources")
	testutil.CheckRows(t, got, `NAMESPACE NAME CPU-REQ MEMORY-REQ
dev web
└── Container app 10 mCPU <none>
prod web
└── Container app 80 mCPU <none>
EVENT NAMESPACE NAME CPU-REQ MEMORY-REQ
MODIFIED dev web
└── Container app <none> <none>`)
}

func TestTableCustomResourceAndJSONPath(t *testing.T) {
	spec := []columnSpec{{Header: "TEAM", Path: `{.metadata.labels.example\.com/team}`}, {Header: "LAST", Path: `.status.conditions[-1].status`}, {Header: "PORT", Path: `spec.ports[*].port`}, {Header: "PROTOCOL", Path: `.spec.ports[*].protocol`}, {Header: "HTTP", Path: `.spec.ports[?(@.port==80)].name`}}
	input := `{"kind":"Example","metadata":{"name":"test","labels":{"example.com/team":"blue"}},
	  "status":{"conditions":[{"status":"Unknown"},{"status":"True"}]},
	  "spec":{"ports":[{"name":"http","port":80},{"name":"dns","port":53,"protocol":"UDP"}]}}`
	got := renderSpec(t, spec, input)
	testutil.CheckRows(t, got, `NAMESPACE NAME TEAM LAST PORT PROTOCOL HTTP
- test blue True http
├── ports http 80 <none>
└── ports dns 53 UDP`)
}

func TestWatchKeepsDisplayWidthsAcrossEvents(t *testing.T) {
	input := `{"type":"ADDED","object":{"kind":"Widget","metadata":{"name":"w"},"x":"e\u0301","y":"a"}}
	          {"type":"ADDED","object":{"kind":"Widget","metadata":{"name":"w"},"x":"東京","y":"b"}}
	          {"type":"ADDED","object":{"kind":"Widget","metadata":{"name":"w"},"x":"e\u0301","y":"longer"}}`
	got := renderSpec(t, []columnSpec{{Header: "X", Path: `.x`}, {Header: "Y", Path: `.y`}}, input)
	want := "EVENT  NAMESPACE  NAME  X  Y\n" +
		"ADDED  -          w     e\u0301  a\n" +
		"EVENT  NAMESPACE  NAME  X     Y\n" +
		"ADDED  -          w     東京  b\n" +
		"ADDED  -          w     e\u0301     longer\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestJSONPathCellValues(t *testing.T) {
	input := `{"kind":"Example","metadata":{"name":"web"},"count":9007199254740993,"ready":false,"ports":[{"n":80},{"n":443}],
	          "labels":{"team":"api"},"note":"one\ntwo","items":[{"value":4},{"value":7}],"optional":null}`
	spec := []columnSpec{{Header: "COUNT", Path: `.count`}, {Header: "READY", Path: `.ready`}, {Header: "PORTS", Path: `.ports`}, {Header: "LABELS", Path: `.labels`}, {Header: "NOTE", Path: `.note`}, {Header: "VALUES", Path: `.items[?(@.value)].value`}, {Header: "OPTIONAL", Path: `.optional`}}
	testutil.CheckRows(t, renderSpec(t, spec, input), `NAMESPACE NAME COUNT READY PORTS LABELS NOTE VALUES OPTIONAL
- web 9007199254740993 false [{"n":80},{"n":443}] {"team":"api"} "one\ntwo" 4, 7 <none>`)
}

func TestTableReportsWriteError(t *testing.T) {
	view := compileSpec(t, []columnSpec{{Header: "NAME", Path: `.metadata.name`}})
	reader, writer := io.Pipe()
	reader.Close()
	defer writer.Close()
	err := renderFixture(writer, view, examplePod, tableOptions{})
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected closed pipe, got %v", err)
	}
}

func TestTableNoHeadersAndKind(t *testing.T) {
	table := compileSpec(t, []columnSpec{{Header: "CONTAINER", Path: `.spec.containers[*].name`}})
	var out strings.Builder
	if err := renderFixture(&out, table, examplePod, tableOptions{showKind: true, noHeaders: true}); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, out.String(), "Pod demo web\n├── Container app\n├── Container sidecar\n└── Container pending")
	input := `{"kind":"List","items":[{"kind":"Deployment","metadata":{"name":"api"}},{"kind":"Service","metadata":{"name":"api"}}]}`
	testutil.CheckRows(t, renderSpec(t, []columnSpec{{Header: "NAME", Path: `.metadata.name`}}, input), "KIND NAME\nDeployment api\nService api")
}
