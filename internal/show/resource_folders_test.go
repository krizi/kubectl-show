package show

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestRearrangingCatalogFoldersPreservesViewsAndRelations(t *testing.T) {
	const col = "columns: [{header: SIGNAL, path: .metadata.name}]"
	base, local := t.TempDir(), t.TempDir()
	podDir := "resource/team A/signals/front/blue"
	testutil.WriteManifest(t, base, podDir+"/resource.yaml", "Resource", "pod", "resource: {apiVersion: v1, kind: Pod}\nrelations: [{id: team-cm, via: nameRef, path: .metadata.name, to: {apiVersion: v1, kind: ConfigMap}}]")
	testutil.WriteView(t, base, podDir+"/signal.yaml", "v1", "Pod", "signal", col)
	testutil.WriteView(t, base, "resource/elsewhere/blue/other.yaml", "v1", "Pod", "other", col)
	testutil.WriteView(t, base, "resource/same/name/blue/only-foreign.yaml", "other.example/v2", "Pod", "only-foreign", col)
	testutil.WriteView(t, base, "resource/shared/all/common.yaml", "*", "*", "common", col)
	testutil.WriteView(t, local, "resource/custom override/signal.yml", "v1", "Pod", "signal", "columns: [{header: OVERRIDE, path: .metadata.name}]")
	dirs := []pluginconfig.CatalogDirectory{{Path: base}, {Path: local}}
	check := func() {
		t.Helper()
		c, err := loadCatalog(os.DirFS("../.."), dirs, pluginconfig.Config{})
		if err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{"pod", "po", "pods", "pod/web"} {
			names, err := c.LayoutNames(token)
			if err != nil || !slices.Contains(names, "common") || !slices.Contains(names, "signal") || !slices.Contains(names, "other") || slices.Contains(names, "only-foreign") {
				t.Fatalf("%s: %v, %v", token, names, err)
			}
		}
		foreign, err := c.LayoutNames("Pod.v2.other.example")
		if err != nil || !slices.Contains(foreign, "only-foreign") || !slices.Contains(foreign, "common") || slices.Contains(foreign, "signal") {
			t.Fatalf("foreign: %v, %v", foreign, err)
		}
		table, err := c.table([]string{"pod"}, []string{"signal"})
		if err != nil || !slices.Contains(table.headers, "OVERRIDE") {
			t.Fatalf("missing overlay: %v, %v", table, err)
		}
		neighbors, err := c.RelationPath("pod", "cm")
		if err != nil || len(neighbors.Levels) != 2 {
			t.Fatalf("relations: %v, %v", neighbors, err)
		}
		if _, err := c.LayoutNames("blue"); err == nil {
			t.Fatal("physical folder name became a resource alias")
		}
	}
	check()
	if err := os.Rename(filepath.Join(base, "resource/team A"), filepath.Join(base, "resource/moved")); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestStandaloneViewIdentity(t *testing.T) {
	const col = "columns: [{header: NAME, path: .metadata.name}]"
	t.Run("field view without resource in its directory", func(t *testing.T) {
		for _, child := range []string{"resource/core/pod", "resource/custom/nested"} {
			dir := t.TempDir()
			testutil.WriteView(t, dir, child+"/orphan.yaml", "v1", "Pod", "orphan", col)
			c, err := testCatalog(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			names, err := c.LayoutNames("pod")
			if err != nil || !slices.Contains(names, "orphan") {
				t.Fatalf("%s: %v, %v", child, names, err)
			}
		}
	})
	t.Run("conflicting views name both files", func(t *testing.T) {
		dir := t.TempDir()
		for _, folder := range []string{"resource/a/pods", "resource/b/metrics"} {
			testutil.WriteView(t, dir, folder+"/load.yaml", "v1", "Pod", "load", col)
		}
		_, err := testCatalog(dir, false)
		if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), "a/pods/load.yaml") || !strings.Contains(filepath.ToSlash(err.Error()), "b/metrics/load.yaml") {
			t.Fatal(err)
		}
	})
	t.Run("version-specific views", func(t *testing.T) {
		dir := t.TempDir()
		for _, version := range []string{"v1", "v2"} {
			folder := "resource/arbitrary/" + version
			testutil.WriteView(t, dir, folder+"/"+version+".yaml", "example.com/"+version, "Project", version, col)
		}
		c, err := testCatalog(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, version := range []string{"v1", "v2"} {
			names, err := c.LayoutNames("Project." + version + ".example.com")
			if err != nil || !slices.Contains(names, version) || slices.Contains(names, "v1") && slices.Contains(names, "v2") {
				t.Fatalf("%s: %v, %v", version, names, err)
			}
		}
	})
}

func TestSharedRelationsKeepViewsOnTheDeclaredVersion(t *testing.T) {
	const col = "columns: [{header: NAME, path: .metadata.name}]"
	primary, secondary := t.TempDir(), t.TempDir()
	testutil.WriteManifest(t, primary, "resource/new/resource.yaml", "Resource", "new", `resource: {apiVersion: example.com/v1, kind: Widget}
versions: [v2]
relations:
  - {id: pod, via: nameRef, path: .spec.pod, to: {apiVersion: v1, kind: Pod}}
`)
	testutil.WriteView(t, primary, "resource/new/stable.yaml", "example.com/v1", "Widget", "stable", col)
	check := func(dirs []pluginconfig.CatalogDirectory, hasV2View bool) {
		t.Helper()
		c, err := loadCatalog(os.DirFS("../.."), dirs, pluginconfig.Config{})
		if err != nil {
			t.Fatal(err)
		}
		for _, version := range []string{"v1", "v2"} {
			key := "Widget." + version + ".example.com"
			names, err := c.LayoutNames(key)
			if err != nil || slices.Contains(names, "stable") != (version == "v1") || slices.Contains(names, "canary") != (version == "v2" && hasV2View) {
				t.Fatalf("%s: %v, %v", key, names, err)
			}
			path, err := c.RelationPath(key, "Pod.v1")
			if err != nil || len(path.Levels) != 2 || path.Levels[0].Kind.Version != version {
				t.Fatalf("%s: %+v, %v", key, path, err)
			}
		}
	}
	check([]pluginconfig.CatalogDirectory{{Path: primary}}, false)
	testutil.WriteView(t, secondary, "resource/a/canary.yaml", "example.com/v2", "Widget", "canary", col)
	check([]pluginconfig.CatalogDirectory{{Path: primary}, {Path: secondary}}, true)
	check([]pluginconfig.CatalogDirectory{{Path: secondary}, {Path: primary}}, true)
	testutil.WriteView(t, primary, "resource/a/canary.yaml", "example.com/v2", "Widget", "canary", col)
	check([]pluginconfig.CatalogDirectory{{Path: primary}}, true)
	// An exact-version display override coexists with shared rules in the
	// same layer, including after the effective catalog has been exported.
	testutil.WriteManifest(t, primary, "labels/widget-v2.yaml", "Resource", "widget-v2",
		"resource: {apiVersion: example.com/v2, kind: Widget}\nrender: 'canary {{.Resource.metadata.name}}'")
	check([]pluginconfig.CatalogDirectory{{Path: primary}}, true)
	c, err := loadCatalog(os.DirFS("../.."), []pluginconfig.CatalogDirectory{{Path: primary}}, pluginconfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	v1, _ := c.RelationIndex().Resolve("Widget.v1.example.com")
	v2, _ := c.RelationIndex().Resolve("Widget.v2.example.com")
	if c.tableForKind(v1).render != nil || c.tableForKind(v2).render == nil {
		t.Fatal("the version-specific label did not apply to just v2")
	}
}

func TestTargetCredentialPathsFollowCatalogRoot(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "catalog")
	file := testutil.WriteManifest(t, root, "team/location.yaml", "Target", "private-metrics", "provider: prometheus\nconnection: {mode: direct, endpoint: 'https://metrics.example', auth: {bearerToken: {file: auth/token}}}")
	for _, p := range []string{file, filepath.Join(root, "moved.yaml")} {
		if p != file {
			if err := os.Rename(file, p); err != nil {
				t.Fatal(err)
			}
		}
		catalog, err := testCatalog(root, true)
		if err != nil {
			t.Fatal(err)
		}
		target := catalog.targets["private-metrics"]
		if got := target.Connection.Auth.BearerToken.File; got != filepath.Join(root, "auth", "token") {
			t.Errorf("credential path: %s", got)
		}
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", root)
		docs, err := ValidateConfig(os.DirFS("../.."), "", p)
		if err != nil || len(docs) != 1 || docs[0].Kind != manifest.Target || !bytes.Contains(docs[0].Spec, []byte(`"file":"auth/token"`)) {
			t.Fatalf("original target: %+v, %v", docs, err)
		}
	}
}
