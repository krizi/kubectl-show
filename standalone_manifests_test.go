package main

import (
	"bytes"
	"github.com/krizi/kubectl-orm/internal/manifest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestStandaloneViewsUseOnlyTheirDocument(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	const manifests = `apiVersion: kubectl-orm.krizi.github.io/v1alpha1
kind: View
metadata: {name: database-phase}
spec:
  name: phase
  resourceRef: {apiVersion: db.example/v1, kind: Database}
  columns: [{header: PHASE, path: .status.phase}]
---
apiVersion: kubectl-orm.krizi.github.io/v1alpha1
kind: View
metadata: {name: local-pv-size}
spec:
  name: size
  resourceRef: {apiVersion: v1, kind: PersistentVolume}
  columns: [{header: PV-CAPACITY, path: .spec.capacity.storage, type: bytes}]
---
apiVersion: kubectl-orm.krizi.github.io/v1alpha1
kind: View
metadata: {name: local-pvc-size}
spec:
  name: size
  resourceRef: {apiVersion: v1, kind: PersistentVolumeClaim}
  columns: [{header: PVC-REQUEST, path: .spec.resources.requests.storage, type: bytes}]
`
	file := testutil.WriteFile(t, dir, "team/budget/anything.yml", manifests)
	for _, path := range []string{file, filepath.Join(dir, "renamed.yaml")} {
		if path != file {
			if err := os.Rename(file, path); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct{ resource, name string }{{"Database.v1.db.example", "phase"}, {"pv", "size"}, {"pvc", "size"}} {
			code, out, stderr := runCLI("", "layouts", tc.resource)
			if code != 0 || !strings.Contains(out, tc.name) {
				t.Fatalf("%s: %s %s", tc.resource, out, stderr)
			}
		}
		code, out, stderr := runCLI("", "config", "validate", path, "-o", "yaml")
		if code != 0 || strings.Count(out, "kind: View\n") != 3 || !strings.Contains(out, "database-phase") {
			t.Fatalf("validate file: %d %s %s", code, out, stderr)
		}
	}
}

func TestFieldViewsOnLiveCRDWithoutResourceManifest(t *testing.T) {
	f := newCatalogDiscoveryFixture(t)
	const ref = "resourceRef: {apiVersion: example.com/v1, kind: ColorBook}\n"
	testutil.WriteFile(t, f.views, "arbitrary/groups/labels.yaml",
		testutil.Manifest("View", "book-pod", "name: reference\n"+ref+"columns: [{header: POD, path: .spec.pod}]")+"---\n"+
			testutil.Manifest("View", "book-namespace", "name: ns\n"+ref+"columns: [{header: NS, path: .metadata.namespace}]"))
	testutil.WriteFile(t, f.views, "kustomize/patch.yaml", "- {op: replace, path: /spec/replicas, value: 2}")
	testutil.WriteFile(t, f.views, "unrelated/config.yml", "hello")
	for _, resource := range []string{"pal/ink", "palettes/ink"} {
		testutil.CheckRows(t, f.success("", resource, "--view", "pal/reference,ns"), "NAMESPACE NAME POD NS\ndemo ink web demo")
	}
}

func TestRenamedClientConfigAndRelativeRoots(t *testing.T) {
	root := userCatalogForTest(t)
	path := testutil.WriteManifest(t, root, "profiles/team-settings.yml", "ClientConfig", "team", "catalog: {paths: [overlays]}")
	testutil.WriteView(t, root, "overlays/deep/inventory.yaml", "v1", "Pod", "site", "columns: [{header: SITE, path: .metadata.name}]")
	for _, args := range [][]string{{"layouts", "pods"}, {"--config", path, "layouts", "pods"}} {
		code, out, err := runCLI("", args...)
		if code != 0 || !strings.Contains(out, "site") {
			t.Fatalf("%v: %q %q", args, out, err)
		}
	}
	code, _, diagnostic := runCLI("", "config", "init")
	if code == 0 || !strings.Contains(diagnostic, path) {
		t.Fatalf("init with existing profile: %s", diagnostic)
	}
	second := testutil.WriteManifest(t, root, "other.yml", "ClientConfig", "second", "{}")
	code, _, diagnostic = runCLI("", "config")
	if code == 0 || !strings.Contains(diagnostic, path) || !strings.Contains(diagnostic, second) {
		t.Fatal(diagnostic)
	}
	code, out, diagnostic := runCLI("", "config", "--config", second)
	if code != 0 || !strings.Contains(out, second) {
		t.Fatalf("%q %q", out, diagnostic)
	}
}

func TestProjectProfileAlsoProvidesCatalogObjects(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	bundle := testutil.Manifest("ClientConfig", "project", "views: {byResource: {core/pod: [cost]}}") + "---\n" +
		testutil.Manifest("View", "pod-cost", "name: cost\nresourceRef: {apiVersion: v1, kind: Pod}\ncolumns: [{header: COST, path: .spec.cost}]")
	file := testutil.WriteFile(t, t.TempDir(), "bundle.yaml", bundle)
	code, out, err := runCLI("", "--config", file, "layouts", "pod")
	if code != 0 || !strings.Contains(out, "cost") {
		t.Fatalf("%q: %s", out, err)
	}
}

func TestNamespacedObjectsAndExportedOverlays(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	for _, v := range []struct{ ns, kind, name string }{{"team", "Pod", "image"}, {"ops", "Node", "cost"}} {
		raw := testutil.Manifest("View", "summary", "name: "+v.name+"\nresourceRef: {apiVersion: v1, kind: "+v.kind+"}\ncolumns: [{header: TEAM, path: .metadata.name}]")
		testutil.WriteFile(t, dir, v.ns+"/catalog.yaml", strings.Replace(raw, "metadata: {", "metadata: {namespace: "+v.ns+", ", 1))
	}
	testutil.WriteManifest(t, dir, "storage.yml", "Unit", "bytes", "types: [{id: page, factor: 4096}]")
	testutil.WriteManifest(t, dir, "pod-topology.yaml", "Resource", "local-pod", "resource: {apiVersion: v1, kind: Pod}\nrender: '{{.Resource.kind}} {{.Resource.metadata.name}}'\nrelations: [{id: custom, via: nameRef, path: .spec.config, to: {apiVersion: v1, kind: ConfigMap}}]")
	code, out, diag := runCLI("", "config", "validate", "-o", "yaml")
	if code != 0 {
		t.Fatal(diag)
	}
	file := testutil.WriteFile(t, t.TempDir(), "export.yaml", out)
	docs, err := manifest.ReadPath(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	var customUnit, customResource, summary int
	for _, d := range docs {
		switch {
		case d.Kind == "View" && d.Name == "summary":
			summary++
		case d.Kind == "Unit" && d.Name == "bytes":
			customUnit++
			if !bytes.Contains(d.Spec, []byte(`"page"`)) || !bytes.Contains(d.Spec, []byte(`"GiB"`)) {
				t.Fatal(string(d.Spec))
			}
		case d.Kind == "Resource" && d.Name == "local-pod":
			customResource++
			if !bytes.Contains(d.Spec, []byte(`"custom"`)) || !bytes.Contains(d.Spec, []byte(`"namespace"`)) ||
				!bytes.Contains(d.Spec, []byte(`"render"`)) || !bytes.Contains(d.Spec, []byte(`"entity"`)) || !bytes.Contains(d.Spec, []byte(`"source"`)) || bytes.Contains(d.Spec, []byte(`"shortNames"`)) {
				t.Fatal(string(d.Spec))
			}
		}
	}
	if customUnit != 1 || customResource != 1 || summary != 2 {
		t.Fatalf("export: %d unit, %d resource, %d views", customUnit, customResource, summary)
	}
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	code, _, diag = runCLI("", "config", "validate", file)
	if code != 0 {
		t.Fatalf("re-importing exported manifest set: %s", diag)
	}
}

func TestViewReferencesMustExist(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	for _, tc := range []struct{ spec, missing string }{
		{"columns: [{header: TYPE, type: unknown-family, path: .spec.size}]", "unknown-family"},
		{"columns: [{header: REL, relation: unknown-relation}]", "unknown-relation"},
		{"columns: [{header: METRIC, target: unknown-target, query: {promql: 'vector(1)'}}]", "unknown-target"},
		{"columns: [{header: METRIC, target: prometheus, scope: unknown-scope, query: {promql: 'vector(1)'}}]", "unknown-scope"},
	} {
		file := testutil.WriteView(t, t.TempDir(), "custom.yml", "example.com/v1", "Database", "sample", tc.spec)
		code, out, diag := runCLI("", "config", "validate", file, "-o", "yaml")
		if code == 0 || out != "" || !strings.Contains(diag, tc.missing) || !strings.Contains(diag, file) {
			t.Fatalf("%d %q: %q", code, out, diag)
		}
	}
}
