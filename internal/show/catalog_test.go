package show

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var tableTestCatalog = sync.OnceValue(func() fs.FS { return testutil.TableCatalog(os.DirFS("../..")) })

func layoutCatalog(dir string, flat bool) (*Catalog, error) {
	return testCatalogOn(tableTestCatalog(), dir, flat, pluginconfig.Config{})
}

func testCatalog(dir string, flat bool) (*Catalog, error) {
	return testCatalogWithSettings(dir, flat, pluginconfig.Config{})
}

func TestEveryCatalogKindHasAStatusWithOnlyMetadata(t *testing.T) {
	c, err := testCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	colors := (pluginconfig.Config{}).EffectiveColors()
	for kind := range c.Resources {
		v, err := c.tableSelections(nil, displaySelections(nil, []string{"status"}), kind)
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		row, err := v.renderNode(t.Context(), testutil.Object(kind, "", "sample"), "", nil)
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		i := slices.Index(v.headers, "STATUS")
		if i < 0 || row.row[i].value == "" || colors[row.row[i].category] == "" {
			t.Errorf("%s: missing status text or category in %v", kind, row.row)
		}
	}
}

func testCatalogWithSettings(dir string, flat bool, settings pluginconfig.Config) (*Catalog, error) {
	return testCatalogOn(os.DirFS("../.."), dir, flat, settings)
}

func testCatalogOn(base fs.FS, dir string, flat bool, settings pluginconfig.Config) (*Catalog, error) {
	var dirs []pluginconfig.CatalogDirectory
	if dir != "" {
		source := pluginconfig.UserCatalog
		if flat {
			source = pluginconfig.EnvironmentCatalog
		}
		dirs = []pluginconfig.CatalogDirectory{{Path: dir, Source: source}}
	}
	return loadCatalog(base, dirs, settings)
}

func TestViewsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "unit/display-only.yaml", "Unit", "display-only", "default: item\ntypes: [{id: item, factor: 1}]")
	testutil.WriteView(t, dir, "resource/account.yaml", "*", "*", "account", "columns: [{header: GLOBAL, path: .metadata.name}]")
	testutil.WriteFile(t, dir, "custom-columns/pod/account", "\uFEFFOLD:.spec.serviceAccountName\r\n")
	testutil.WriteView(t, dir, "resource/pod/account.yml", "v1", "Pod", "account", "columns: [{header: ACCOUNT, path: .spec.serviceAccountName}]")
	testutil.WriteView(t, dir, "resource/overview.yaml", "*", "*", "overview", "columns: [{header: LOCAL, path: .metadata.name}]")
	testutil.WriteView(t, dir, "renamed.yml", "v1", "Pod", "image", "columns: [{header: LOCAL_IMAGE, path: '.spec.containers[*].image'}]")
	testutil.WriteView(t, dir, "resource/pod/invalid.yaml", "v1", "Pod", "invalid", "columns: [{header: A, paht: .typo}]")
	c, err := LoadCatalog(os.DirFS("../.."), pluginconfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, name, header string }{
		{"pod", "account", "ACCOUNT"}, {"pod", "image", "LOCAL_IMAGE"},
		{"deployment", "account", "GLOBAL"}, {"service", "overview", "LOCAL"}, {"pod", "overview", "LOCAL"},
	} {
		v, err := c.table([]string{tc.kind}, []string{tc.name})
		if err != nil || !slices.Contains(v.headers, tc.header) {
			t.Fatalf("%+v: %v, %v", tc, v, err)
		}
	}
	for _, name := range []string{"missing", "invalid"} {
		_, err := c.table([]string{"pod"}, []string{name})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	all, err := testCatalog(filepath.Join(dir, "does-not-exist"), true)
	if err != nil {
		t.Fatal(err)
	}
	bundled, err := all.LayoutNames("")
	if err != nil {
		t.Fatal(err)
	}
	if got := all.QueryViewNames(); !slices.Equal(got, []string{"container-images", "events", "pod-placement", "secret-refs"}) || len(bundled) != 0 {
		t.Fatalf("bundled queries %v, full listing %v", got, bundled)
	}
	listed, err := c.LayoutNames("")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listed, "pod/account") {
		t.Fatalf("unexpected view catalog: %v", listed)
	}
	for _, name := range listed {
		if name == "types" || name == "display-only" || strings.HasPrefix(name, "unit/") || strings.HasPrefix(name, "resource/") || strings.HasPrefix(name, "custom-columns/") {
			t.Errorf("filesystem entry listed as a view: %s", name)
		}
	}
}

func TestCatalogRejectsDuplicateYAMLFiles(t *testing.T) {
	for _, tc := range []struct{ path, contents string }{
		{"unit/duplicate", "default: item\ntypes: [{id: item, factor: 1}]"},
		{"resource/pod/duplicate", "columns: [{header: TEAM, path: .spec.team}]"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			dir := t.TempDir()
			for _, ext := range []string{".yaml", ".yml"} {
				if strings.HasPrefix(tc.path, "unit/") {
					testutil.WriteManifest(t, dir, tc.path+ext, "Unit", "duplicate", tc.contents)
				} else {
					testutil.WriteView(t, dir, tc.path+ext, "v1", "Pod", "duplicate", tc.contents)
				}
			}
			if _, err := testCatalog(dir, true); err == nil || !strings.Contains(err.Error(), "duplicate") {
				t.Fatalf("duplicate files %s: %v", tc.path, err)
			}
		})
	}
}

func TestCatalogRejectsOverlappingVersionsInEitherFileOrder(t *testing.T) {
	for _, sharedFirst := range []bool{false, true} {
		dir := t.TempDir()
		first := "resource: {apiVersion: example.com/v1, kind: Widget}\nversions: [v2]\n"
		second := "resource: {apiVersion: example.com/v2, kind: Widget}\nscopes: {items: {path: '.spec.items[*]'}}\n"
		if !sharedFirst {
			first, second = second, first
		}
		testutil.WriteManifest(t, dir, "resource/example.com/first/resource.yaml", "Resource", "first", first)
		testutil.WriteManifest(t, dir, "resource/example.com/second/resource.yaml", "Resource", "second", second)
		_, err := testCatalog(dir, false)
		if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), "first/resource.yaml") ||
			!strings.Contains(filepath.ToSlash(err.Error()), "second/resource.yaml") || !strings.Contains(err.Error(), "v2") {
			t.Errorf("shared definition first %t: %v", sharedFirst, err)
		}
	}
}

func TestLegacyViewForVersionedBuiltinIsScopedToItsGroup(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/horizontalpodautoscaler/size.yaml", "autoscaling/v2", "HorizontalPodAutoscaler", "size", "columns: [{header: SIZE, path: .spec.minReplicas}]")
	testutil.WriteManifest(t, dir, "resource/example.com/horizontalpodautoscaler/resource.yaml", "Resource", "horizontalpodautoscaler", "resource: {apiVersion: example.com/v1, kind: HorizontalPodAutoscaler}\n")
	c, err := testCatalog(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for resource, want := range map[string]bool{"HorizontalPodAutoscaler.v2.autoscaling": true, "HorizontalPodAutoscaler.v1.example.com": false} {
		names, err := c.LayoutNames(resource)
		if err != nil || slices.Contains(names, "size") != want {
			t.Errorf("%s: views %v, error %v", resource, names, err)
		}
	}
}

func TestAutoscalerRelationsUseFieldsFromTheSelectedAPIVersion(t *testing.T) {
	c, err := testCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	cm := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	for _, version := range []string{"v1", "v2"} {
		hpa := schema.GroupVersionKind{Group: "autoscaling", Version: version, Kind: "HorizontalPodAutoscaler"}
		routes := c.Graph(hpa).Routes(hpa, cm, orm.ForwardOnly)
		if (len(routes) > 0) != (version == "v2") {
			t.Errorf("autoscaling/%s object metric reference: got %d routes", version, len(routes))
		}
	}
}

func TestViewLocalTypes(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "units.yaml", "*", "*", "units", `units:
  - {id: B, unitType: exact, factor: 1}
  - {id: GiB, unitType: exact, factor: 1073741824}
  - {id: page, unitType: paper, factor: 4096, icon: pg, render: '{{.Icon}}={{.Value}} ({{.ID}})'}
types:
  - {id: fileSize, unitType: bytes, unit: GB}
  - {id: measuredMB, unitType: bytes, inputUnit: MB}
  - {id: byteCount, unitType: exact}
  - {id: gibCount, unitType: exact, unit: GiB}
  - {id: pages, unitType: paper, unit: page}
columns:
  - {header: STORAGE, path: .storage, type: fileSize}
  - {header: MEMORY, path: .memory, type: bytes}
  - {header: CPU, path: .cpu, type: cpu}
  - {header: HALF, path: .cores, type: cpu}
  - {header: PAGES, path: .page, type: pages}
  - {header: INPUT, path: .count, type: measuredMB}
  - {header: EXACT, path: .huge, type: byteCount}
  - {header: TINY, path: .one, type: gibCount}
  - {header: MISSING, path: .missing, type: cpu}`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table(nil, []string{"units"})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	input := `{"kind":"Sample","storage":"3G","memory":"1Gi","cpu":"4m","cores":"500m","page":"8Ki","count":2000,"huge":9007199254740993,"one":1}`
	if err := renderFixture(&out, v, input, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, out.String(), `NAMESPACE NAME STORAGE MEMORY CPU HALF PAGES INPUT EXACT TINY MISSING
- - 2.79 GiB 1.00 GiB 4 mCPU 500 mCPU pg=2 (page) 1.86 GiB 9007199254740993 B 9.31323e-10 GiB <none>`)
	if _, err := c.units.formatter("pages"); err == nil {
		t.Fatal("view-local type escaped into global registry")
	}
	for i, body := range []string{
		"columns: [{header: BAD, path: .x, type: bytes, unit: mCPU}]",
		"columns: [{header: BAD, path: .x, type: missing}]",
		"units: [{id: broken, unitType: bytes, factor: 0}]\ncolumns: []",
		"units: [{id: broken, unitType: bytes, factor: 1, render: '{{'}]\ncolumns: [{header: X, path: .x}]",
		"columns: [{header: X, path: .x, paths: [.y]}]",
	} {
		f := fmt.Sprintf("bad%d", i)
		testutil.WriteView(t, dir, f+".yaml", "*", "*", f, body)
		c, err := testCatalog(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.table(nil, []string{f}); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestCustomFieldOwnershipAndCommas(t *testing.T) {
	spec := []columnSpec{{Header: "CPU", Path: `.spec['containers'][*].cpu`}, {Header: "KEY", Path: `.spec.containers[*].env[?(@.value=="red,blue")].name`}}
	input := `{"kind":"Pod","metadata":{"name":"web"},"spec":{"containers":[{"name":"app","cpu":"1","env":[{"name":"COLOR","value":"red,blue"}]},{"name":"proxy","cpu":"2"}]}}`
	testutil.CheckRows(t, renderSpec(t, spec, input), "NAMESPACE NAME CPU KEY\n- web\n├── Container app 1 COLOR\n└── Container proxy 2 <none>")
}

func TestViewAlternativesAndCustomRender(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "unit/bytes.yaml", "Unit", "bytes", `default: KiB
render: '{{.Amount.FloatString 2}} {{.Label}}'
types:
  - {id: block, factor: 4096, label: blk}`)
	testutil.WriteView(t, dir, "resource/sample.yaml", "*", "*", "sample", `columns:
  - header: FIRST
    paths: [.missing, .empty, .fallback]
  - header: LITERAL
    paths: [.literal, .fallback]
  - header: SIZE
    path: .size
    type: bytes
  - {header: BLOCKS, path: .blocks, type: bytes}
  - header: END
    path: .fallback`)
	c, err := catalogWithRangeYAML(t, dir, `  bytes:
    - {from: 0, unit: KiB, decimals: 1}
    - {from: 1 block, unit: block, decimals: 3}`)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table(nil, []string{"sample"})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := renderFixture(&out, v, `{"kind":"Sample","empty":"","literal":"<none>","fallback":"end","size":"2 KiB","blocks":"6 KiB"}`, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, out.String(), "NAMESPACE NAME FIRST LITERAL SIZE BLOCKS END\n- - <none> 2.00 KiB 1.50 blk end")
	out.Reset()
	err = renderFixture(&out, v, `{"kind":"Sample","size":"4 mCPU"}`, tableOptions{})
	if err == nil || !strings.Contains(err.Error(), "invalid bytes quantity") {
		t.Fatalf("wrong dimension: %v", err)
	}
}

func TestUnitFamilyAndTypeRender(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "unit/pack.yaml", "Unit", "pack", `default: pair
render: '{{with .Icon}}{{.}} {{end}}{{.Value}} {{.Label}}'
types:
  - {id: one, factor: 1}
  - {id: pair, factor: 2, label: pairs, icon: '◇'}
  - {id: four, factor: 4, label: fours, icon: '◆', render: '{{.Label}}={{.Amount.FloatString 1}} {{.Icon}}'}`)
	testutil.WriteView(t, dir, "resource/pack-size.yml", "*", "*", "pack-size", `columns:
  - {header: PAIRS, path: .pairs, type: pack}
  - {header: SINGLE, path: .single, type: pack}
  - {header: FOUR, path: .four, type: pack}`)
	c, err := catalogWithRangeYAML(t, dir, `  pack:
    - {from: 0, unit: one, decimals: 0}
    - {from: 1 pair, unit: pair, decimals: 0}
    - {from: 2 four, unit: four, decimals: 2}`)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table(nil, []string{"pack-size"})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := renderFixture(&out, v, `{"kind":"Package","pairs":4,"single":1,"four":8}`, tableOptions{}); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, out.String(), "NAMESPACE NAME PAIRS SINGLE FOUR\n- - ◇ 2 pairs 1 one fours=2.0 ◆")
}

func TestColumnUnitMigration(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"field", "columns: [{header: SIZE, path: .size, type: bytes, unit: MB}]"},
		{"metric", "columns: [{header: SIZE, type: bytes, target: metrics-server, unit: MiB}]"},
		{"projection", "rows: [{virtual: {apiVersion: virtual/v1, kind: Env}, columns: [{header: SIZE, path: .value, type: bytes, unit: null}]}]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.WriteView(t, dir, "resource/core/pod/legacy-unit.yaml", "v1", "Pod", "legacy-unit", tc.body)
			c, err := testCatalog(dir, true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.table([]string{"pod"}, []string{"legacy-unit"})
			for _, want := range []string{"legacy-unit.yaml", "SIZE", "units.bytes"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("expected migration guidance including %s, got %v", want, err)
				}
			}
		})
	}
}

func TestInvalidUnitFamily(t *testing.T) {
	for _, tc := range []struct{ name, body, diagnostic string }{
		{"family orientation", "orientation: bottom\ntypes: [{id: item, factor: 1}]", "orientation"},
		{"type orientation", "types: [{id: item, factor: 1, orientation: bottom}]", "orientation"},
		{"missing default", "default: missing-unit\ntypes: [{id: item, factor: 1}]", "missing-unit"},
		{"bad factor", "types: [{id: item, factor: 0}]", "factor"},
		{"family render", "render: '{{'\ntypes: [{id: item, factor: 1}]", "render"},
		{"type render", "types: [{id: item, factor: 1, render: '{{'}]", "render"},
		{"duplicate type", "types: [{id: item, factor: 1}, {id: item, factor: 2}]", "item"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.WriteManifest(t, dir, "unit/count.yaml", "Unit", "count", tc.body)
			testutil.WriteView(t, dir, "resource/count.yaml", "*", "*", "count", "columns: [{header: COUNT, path: .count, type: count}]")
			c, err := testCatalog(dir, true)
			if err == nil {
				_, err = c.table(nil, []string{"count"})
			}
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Errorf("error for %s = %v, want %q", tc.name, err, tc.diagnostic)
			}
		})
	}
}

func BenchmarkWideLastColumn(b *testing.B) {
	for _, width := range []int{4, 4096} {
		b.Run(fmt.Sprintf("width%d", width), func(b *testing.B) {
			rows := make([]tableRow, 500)
			for i := range rows {
				rows[i] = tableRow{{}, {value: "Pod"}, {value: "demo"}, {value: fmt.Sprint(i)}, {value: "ok"}}
			}
			rows[0][4].value = strings.Repeat("x", width)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				p := tablePrinter{headers: []string{"EVENT", "KIND", "NAMESPACE", "NAME", "NOTE"}}
				if err := p.write(io.Discard, rows); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
