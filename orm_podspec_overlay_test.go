package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMCustomPodSpecOverlay(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", base)
	testutil.WriteManifest(t, base, "work.yaml", "Resource", "work", `entity:
  name: WorkSlice
  source: {apiVersion: jobs.example/v1, kind: WorkSlice}
  podSpecPath: .spec.original
  associations:
    - name: node
      many-to-one: {entity: Node}
      inverse: pinnedWorkloads
      join: {via: nameRef, path: .spec.pinned}`)
	const in = `apiVersion: jobs.example/v1
kind: WorkSlice
metadata: {name: workers}
spec:
  pinned: manual
  original:
    containers: [{name: stale, image: stale:1}]
    volumes: [{name: prior, secret: {secretName: missing}}]
  revised:
    nodeName: ignored
    containers:
      - name: app
        image: active:1
        env: [{name: VALUE, valueFrom: {secretKeyRef: {name: valid, key: pass}}}]
    initContainers: [{name: init, image: setup:2}]
---
apiVersion: v1
kind: Node
metadata: {name: manual}
---
apiVersion: v1
kind: Secret
metadata: {name: valid}
stringData: {pass: x}
`
	query := []string{"query", "SELECT c.image FROM WorkSlice w JOIN w.templateContainers c ORDER BY c.name", "--flat", "-f", "-"}
	code, out, diag := runCLI(in, query...)
	if code != 0 || strings.Join(strings.Fields(out), " ") != "image stale:1" {
		t.Fatalf("initial PodSpec: %d %s%s", code, out, diag)
	}
	profile := testutil.WriteFile(t, t.TempDir(), "profile.yaml", testutil.Manifest("ClientConfig", "test", "{}")+"---\n"+testutil.Manifest("Resource", "override", `entity:
  name: WorkSlice
  source: {apiVersion: jobs.example/v1, kind: WorkSlice}
  podSpecPath: .spec.revised`))
	moved := func(t *testing.T, flags ...string) {
		t.Helper()
		run := func(args ...string) string {
			t.Helper()
			code, out, diag := runCLI(in, append(append([]string{}, flags...), args...)...)
			if code != 0 {
				t.Fatalf("%v: %d %s%s", args, code, out, diag)
			}
			return out
		}
		testutil.CheckRows(t, run(query...), "image\nactive:1\nsetup:2")
		testutil.CheckRows(t, run("query", "SELECT n.name,w.name FROM Node n JOIN n.pinnedWorkloads w", "--flat", "-f", "-"), "name name\nmanual workers")
		images := run("view", "container-images", "-f", "-")
		if !strings.Contains(images, "active:1") || !strings.Contains(images, "setup:2") || strings.Contains(images, "stale:1") {
			t.Fatalf("container-images:\n%s", images)
		}
		check := run("check", "-f", "-")
		if !strings.Contains(check, "env-secret") || !strings.Contains(check, ".spec.revised.containers[0].env[0]") || strings.Contains(check, ".spec.original") {
			t.Fatalf("check:\n%s", check)
		}
	}
	t.Run("layered", func(t *testing.T) { moved(t, "--config", profile) })
	code, bundle, diag := runCLI("", "--config", profile, "config", "validate", "-o", "yaml")
	if code != 0 {
		t.Fatalf("export: %d %s", code, diag)
	}
	exported := t.TempDir()
	testutil.WriteFile(t, exported, "bundle.yaml", bundle)
	t.Run("reloaded export", func(t *testing.T) {
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", exported)
		moved(t)
	})
}

func TestORMPodSpecOverlayRebindsContainerScope(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", base)
	testutil.WriteManifest(t, base, "deployment.yaml", "Resource", "deployment", `entity:
  name: Deployment
  source: {apiVersion: apps/v1, kind: Deployment}
  scopes: {container: {path: '.spec.selected[*]'}}`)
	const in = `apiVersion: apps/v1
kind: Deployment
metadata: {name: release}
spec:
  template: {spec: {containers: [{name: stale, image: stale:1}]}}
  selected: [{name: chosen, image: selected:1}]
`
	for _, query := range []string{
		"SELECT d.name,c.image FROM Deployment d JOIN d.templateContainers c",
		"SELECT d.name,c.image FROM Container c JOIN c.deploymentTemplate d",
	} {
		code, out, diag := runCLI(in, "query", query, "--flat", "-f", "-")
		if code != 0 {
			t.Fatalf("%s: %d %s%s", query, code, out, diag)
		}
		testutil.CheckRows(t, out, "name image\nrelease selected:1")
	}
}
