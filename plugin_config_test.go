package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestConfigViewsOnStorageQuery(t *testing.T) {
	dir := t.TempDir()
	objects := testutil.WriteFile(t, dir, "storage.yaml", `apiVersion: v1
kind: List
items:
  - apiVersion: storage.k8s.io/v1
    kind: StorageClass
    metadata: {name: fast}
  - apiVersion: v1
    kind: PersistentVolumeClaim
    metadata: {name: data, namespace: demo}
    spec: {storageClassName: fast, volumeName: disk, resources: {requests: {storage: 5Gi}}}
  - apiVersion: v1
    kind: PersistentVolume
    metadata: {name: disk}
    spec: {capacity: {storage: 8Gi}, claimRef: {name: data, namespace: demo}}
`)
	f := newRelationFixture(t, objects, "storage.k8s.io")
	// The StorageClass also offers size. Only an explicit selection should enable it there.
	testutil.WriteView(t, f.views, "resource/storage.k8s.io/storageclass/size.yaml", "storage.k8s.io/v1", "StorageClass", "size", "columns: [{header: CLASS, path: .metadata.name}]")
	settings := testutil.WriteManifest(t, dir, "settings.yaml", "ClientConfig", "profile", `views:
  default: [overview]
  byResource:
    core/persistentvolume: [size]
    core/persistentvolumeclaim: [size]
`)
	query := []string{"pv", "-A", "--config", settings, "--query", "sc <- pvc -> pv"}
	out := f.success("", query...)
	testutil.CheckRows(t, out, `NAMESPACE NAME CAPACITY
- StorageClass/fast
demo └── PersistentVolumeClaim/data 5.00 GiB
- └── PersistentVolume/disk 8.00 GiB`)
	out = f.success("", append(query, "--view", "size")...)
	if !strings.Contains(out, "CLASS") || !strings.Contains(out, "8.00 GiB") {
		t.Fatalf("explicit size on all three levels:\n%s", out)
	}
	out = f.success("", "--config", settings, "pv/disk")
	testutil.CheckRows(t, out, "NAME CAPACITY\ndisk 8.00 GiB")
	out = f.success("", "--config", settings, "pv/disk", "--view", "name")
	if strings.Contains(out, "CAPACITY") || !strings.Contains(out, "disk") {
		t.Fatalf("explicit view on a named resource:\n%s", out)
	}
}

func TestConfigCatalogAndFlagPrecedence(t *testing.T) {
	f := newAPIFixture(t)
	userDir := userCatalogForTest(t)
	writeView := func(dir, name, header string) {
		testutil.WriteView(t, dir, "resource/core/pod/"+name+".yaml", "v1", "Pod", name, "columns: [{header: "+header+", path: .status.phase}]")
	}
	writeView(userDir, "phase", "USER")
	writeView(filepath.Join(userDir, "..", "first"), "phase", "FIRST")
	writeView(filepath.Join(userDir, "..", "first"), "first-only", "FIRST")
	writeView(filepath.Join(userDir, "..", "second"), "phase", "SECOND")
	testutil.WriteManifest(t, userDir, "config.yaml", "ClientConfig", "profile", `catalog: {paths: [../first, ../second]}
table: {noHeaders: true, showKind: true}
views: {default: [name], byResource: {core/pod: [phase]}}
`)
	if out := f.success("", "layouts", "po"); !slices.Contains(strings.Fields(out), "first-only") {
		t.Fatalf("first catalog missing from views:\n%s", out)
	}
	if out := f.success("", "relations", "deploy", "po", "--show-views"); !strings.Contains(out, "first-only") {
		t.Fatalf("first catalog missing from relations:\n%s", out)
	}
	if f.requested("/api") {
		t.Fatal("offline commands contacted the API")
	}
	testutil.CheckRows(t, f.success("", "po/web"), "Pod demo web Running")
	testutil.CheckRows(t, f.success("", "-f", f.manifest), "Pod demo web Running")
	out := f.success("", "pods", "--no-headers=false", "--show-kind=false")
	testutil.CheckRows(t, out, "NAMESPACE NAME SECOND\ndemo web Running")
	testutil.CheckRows(t, f.success("", "-f", f.manifest, "--view", "name"), "Pod demo web")

	// The project file replaces the settings, while the native user catalog stays in the search path.
	project := testutil.WriteManifest(t, t.TempDir(), "project.yaml", "ClientConfig", "profile", "views: {default: [phase]}")
	testutil.CheckRows(t, f.success("", "--config", project, "pod/web"), "NAMESPACE NAME USER\ndemo web Running")
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", f.views)
	writeView(f.views, "phase", "ENV")
	testutil.CheckRows(t, f.success("", "po/web", "--no-headers=false"), "KIND NAMESPACE NAME ENV\nPod demo web Running")
	out = f.success("", "layouts", "po")
	if slices.Contains(strings.Fields(out), "first-only") {
		t.Fatal("environment override also loaded the catalog.paths directories")
	}
}

func TestConfigViewValidationUsesOnlyVisibleQueryKinds(t *testing.T) {
	f := newRelationAPI(t)
	settings := testutil.WriteManifest(t, t.TempDir(), "plugin.yaml", "ClientConfig", "profile", "views: {byResource: {core/pod: [missing-view]}}")
	code, out, diagnostic := f.run("", "po", "--config", settings, "--query", "sts -> pods")
	if code == 0 || out != "" || !strings.Contains(diagnostic, "missing-view") || !strings.Contains(diagnostic, "Pod") {
		t.Fatalf("missing Pod default: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	if f.requested("/namespaces/") {
		t.Fatal("query fetched objects before checking their default views")
	}
	out = f.success("", "--config", settings, "pod/db-0", "--query", "sts -> pv")
	if !strings.Contains(out, "PersistentVolume/disk-0") || strings.Contains(out, "Pod/") {
		t.Fatalf("default on a hidden anchor affected the query:\n%s", out)
	}
}

func TestConfigDiscoveryAndCRDDefaults(t *testing.T) {
	f := newCatalogDiscoveryFixture(t)
	testutil.WriteManifest(t, f.views, "resource/example.com/colorbook/resource.yaml", "Resource", "colorbook", "resource: {apiVersion: example.com/v1, kind: ColorBook}\nversions: [v1beta1]\n")
	const target = "columns: [{header: TARGET, path: .spec.pod}]"
	testutil.WriteView(t, f.views, "resource/example.com/colorbook/target.yaml", "example.com/v1", "ColorBook", "target", target)
	testutil.WriteView(t, f.views, "resource/older-books/target.yaml", "example.com/v1beta1", "ColorBook", "target", target)
	settings := testutil.WriteManifest(t, t.TempDir(), "plugin.yaml", "ClientConfig", "profile", `relations: {discover: true}
views:
  byResource:
    example.com/colorbook: [target]
    other.example/colorbook: [unavailable]
`)
	out := f.success("", "relations", "--config", settings, "--discover=false")
	if !strings.Contains(out, "ColorBook.v1.example.com") || f.requested("/api") {
		t.Fatal("explicit --discover=false did not keep relations offline")
	}
	if out := f.success("", "--config", settings, "layouts", "pod"); !strings.Contains(out, "overview") || f.requested("/api") {
		t.Fatalf("views with relations discovery enabled: %s", out)
	}
	f.success("", "--config", settings, "relations", "jr")
	if !f.requested("/apis/example.com/v1") {
		t.Fatal("relations.discover did not enable discovery")
	}
	for _, resource := range []string{"pal/ink", "palettes.v1beta1.example.com/ink"} {
		testutil.CheckRows(t, f.success("", resource, "--config", settings), "NAMESPACE NAME TARGET\ndemo ink web")
	}
}

func TestConfigDiagnosticsAndLegacyDirectory(t *testing.T) {
	root := userCatalogForTest(t)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken", "{"))
	settings := testutil.WriteManifest(t, root, "config.yaml", "ClientConfig", "profile", "catalog: {paths: [does-not-exist]}")
	code, out, diagnostic := runCLI("", "layouts", "pod")
	if code == 0 || out != "" || !strings.Contains(diagnostic, settings) || !strings.Contains(diagnostic, "does-not-exist") {
		t.Fatalf("missing catalog: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", root)
	testutil.WriteView(t, root, "loose.yaml", "*", "*", "loose", "columns: [{header: PHASE, path: .status.phase}]")
	code, out, diagnostic = runCLI("", "layouts", "pod")
	names := strings.Fields(out)
	if code != 0 || !slices.Contains(names, "loose") || slices.Contains(names, "config") {
		t.Fatalf("legacy directory contains the active config: code %d, stdout %q, stderr %q", code, out, diagnostic)
	}
	if alternate := filepath.Join(root, "CONFIG.YAML"); fileExistsWithSameIdentity(settings, alternate) {
		code, out, diagnostic = runCLI("", "layouts", "pod", "--config", alternate)
		if code != 0 || slices.Contains(strings.Fields(out), "config") {
			t.Fatalf("settings listed under a different spelling: code %d, stdout %q, stderr %q", code, out, diagnostic)
		}
	}
	missing := filepath.Join(root, "missing.yaml")
	for _, args := range [][]string{{"--config", missing, "layouts"}, {"relations", "--config", missing}, {"pod", "--config", missing}} {
		code, out, diagnostic := runCLI("", args...)
		if code == 0 || out != "" || !strings.Contains(diagnostic, missing) {
			t.Errorf("%v: code %d, stdout %q, stderr %q", args, code, out, diagnostic)
		}
	}
	testutil.WriteManifest(t, root, "config.yaml", "ClientConfig", "profile", "table: {noHeadres: true}")
	for _, args := range [][]string{{"version"}, {"--version"}, {"--help"}, {"relations", "--help"}, {"help", "layouts"}} {
		code, out, diagnostic := runCLI("", args...)
		if code != 0 || out == "" || diagnostic != "" {
			t.Errorf("%v with malformed user config: code %d, stdout %q, stderr %q", args, code, out, diagnostic)
		}
	}
}

func fileExistsWithSameIdentity(a, b string) bool {
	first, errA := os.Stat(a)
	second, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(first, second)
}

func TestClientProfileDiscoveryOnlyValidatesItsOwnKind(t *testing.T) {
	userDir := userCatalogForTest(t)
	active := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", active)
	testutil.WriteManifest(t, userDir, "nested/profile.yaml", "ClientConfig", "mine", "table: {noHeaders: true}")
	bad := testutil.Manifest("View", "invalid NAME", "name: broken")
	testutil.WriteFile(t, userDir, "unused.yaml", bad+"---\napiVersion: kubectl-orm.krizi.github.io/v99\nkind: Unit\nmetadata: {}\n")
	testutil.WriteFile(t, userDir, "broken.yaml", "apiVersion: kubectl-orm.krizi.github.io/v1alpha1\nkind: View\n# Used with ClientConfig\nspec: [\n")
	input := "apiVersion: v1\nkind: Pod\nmetadata: {name: web}\n"
	code, out, msg := runCLI(input, "--offline", "-f", "-")
	if code != 0 || msg != "" {
		t.Fatalf("inactive catalog prevented loading the profile: %d %s", code, msg)
	}
	testutil.CheckRows(t, out, "default web")
	activeView := testutil.WriteFile(t, active, "used.yaml", bad)
	if code, _, msg := runCLI("", "layouts", "pod"); code == 0 || !strings.Contains(msg, activeView) {
		t.Fatalf("invalid active view: %d %s", code, msg)
	}
	badProfile := testutil.WriteManifest(t, userDir, "nested/profile.yaml", "ClientConfig", "invalid NAME", "{}")
	if code, _, msg := runCLI("", "layouts", "pod"); code == 0 || !strings.Contains(msg, badProfile) {
		t.Fatalf("invalid selected profile: %d %s", code, msg)
	}
}
