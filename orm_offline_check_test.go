package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMReciprocalVolumeBindings(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	pv := func(name, claim, phase string) string {
		doc := "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: " + name + "\n"
		if claim != "" {
			doc += "spec:\n  claimRef:\n    name: " + claim + "\n    namespace: apps\n    uid: uid-" + claim + "\n"
		}
		return doc + "status:\n  phase: " + phase + "\n---\n"
	}
	pvc := func(name, volume, phase string) string {
		doc := "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  namespace: apps\n  name: " + name + "\n  uid: uid-" + name + "\n"
		if volume != "" {
			doc += "spec:\n  volumeName: " + volume + "\n"
		}
		return doc + "status:\n  phase: " + phase + "\n---\n"
	}
	disks := pv("disk-a", "a", "Bound") + pv("disk-b", "b", "Bound")
	for _, tc := range []struct {
		name, input, want string
		code              int
	}{
		{"bound pairs", disks + pvc("a", "disk-a", "Bound") + pvc("b", "disk-b", "Bound"), "0 broken", 0},
		{"crossed pairs", disks + pvc("a", "disk-b", "Bound") + pvc("b", "disk-a", "Bound"), "reciprocal PersistentVolumeClaim/apps/a.volume", 1},
		{"reservation by claim", pv("disk-a", "", "Available") + pvc("a", "disk-a", "Pending"), "0 broken", 0},
		{"reservation by volume", pv("disk-a", "a", "Available") + pvc("a", "", "Pending"), "0 broken", 0},
		{"bound claim without volume", pvc("a", "", "Bound"), ".spec.volumeName", 1},
		{"bound volume without claim", pv("disk-a", "", "Bound"), ".spec.claimRef", 1},
		{"bound with missing backlink", pv("disk-a", "a", "Bound") + pvc("a", "", "Pending"), "reciprocal PersistentVolumeClaim/apps/a.volume", 1},
		{"wrong namespace", strings.Replace(pv("disk-a", "a", "Bound"), "namespace: apps", "namespace: other", 1) + pvc("a", "disk-a", "Bound"), "PersistentVolumeClaim/other/a", 1},
		{"wrong UID", strings.Replace(pv("disk-a", "a", "Bound"), "uid-a", "stale-uid", 1) + pvc("a", "disk-a", "Bound"), "UID mismatch", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, diag := runCLI(tc.input, "check", "--offline", "-f", "-")
			if code != tc.code || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d: %s%s", code, out, diag)
			}
		})
	}
	policy := testutil.WriteFile(t, t.TempDir(), "policy.yaml", `allowMissing:
  - from:
      apiVersion: v1
      kind: PersistentVolumeClaim
      namespace: apps
      name: a
    relation: volume
    to:
      apiVersion: v1
      kind: PersistentVolume
      name: disk-a
    reason: managed in the storage repository
`)
	claim := pvc("a", "disk-a", "Bound")
	code, out, diag := runCLI(claim, "check", "--offline", "-f", "-", "--policy", policy)
	if code != 0 || !strings.Contains(out, "ALLOWED") {
		t.Fatalf("external volume: exit %d: %s%s", code, out, diag)
	}
	code, out, diag = runCLI(claim+pv("disk-a", "", "Available"), "check", "--offline", "-f", "-", "--policy", policy)
	if code != 1 || !strings.Contains(out, "reciprocal PersistentVolume/disk-a.claim") {
		t.Fatalf("present volume without backlink: exit %d: %s%s", code, out, diag)
	}
}

func TestORMServiceAccountCardinality(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const accounts = "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: a\n---\napiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: b\n---\n"
	for _, owner := range []struct{ name, header, indent string }{
		{"Pod", "apiVersion: v1\nkind: Pod\nmetadata:\n  name: example\nspec:\n", "  "},
		{"Deployment", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: example\nspec:\n  replicas: 0\n  template:\n    spec:\n", "      "},
	} {
		for _, tc := range []struct {
			name, fields string
			code         int
		}{
			{"legacy", "serviceAccount: a", 0},
			{"matching aliases", "serviceAccount: a\nserviceAccountName: a", 0},
			{"conflicting aliases", "serviceAccount: b\nserviceAccountName: a", 1},
		} {
			t.Run(owner.name+"/"+tc.name, func(t *testing.T) {
				spec := owner.indent + strings.ReplaceAll(tc.fields, "\n", "\n"+owner.indent) + "\n"
				code, out, diag := runCLI(accounts+owner.header+spec, "check", "--offline", "-f", "-")
				if code != tc.code || tc.code == 1 && !strings.Contains(out, "service-account violates many-to-one") {
					t.Fatalf("exit %d: %s%s", code, out, diag)
				}
				query := `SELECT o."service-account".name AS account FROM ` + owner.name + " o"
				code, out, diag = runCLI(accounts+owner.header+spec, "query", query, "--flat", "--offline", "-f", "-")
				if code != tc.code || tc.code == 0 && strings.Join(strings.Fields(out), " ") != "account a" || tc.code == 1 && !strings.Contains(diag, "returned 2 targets") {
					t.Fatalf("join: exit %d: %s%s", code, out, diag)
				}
			})
		}
	}
}

func TestORMCheckReferencedMembers(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const resources = `apiVersion: v1
kind: Service
metadata: {name: backend}
spec: {ports: [{name: web, port: 80, targetPort: 8080}]}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: edge}
spec: {listeners: [{name: http, port: 80}, {name: https, port: 443}]}
---
`
	const ingress = `apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: web}
spec:
  defaultBackend: {service: {name: backend, port: {name: %s}}}
  rules: [{http: {paths: [{backend: {service: {name: backend, port: {number: %d}}}}]}}]
`
	const route = `apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: web}
spec:
  parentRefs: [%s]
  rules: [{backendRefs: [{name: backend, port: %d}]}]
`
	for _, tc := range []struct {
		name, input string
		code        int
		want        string
	}{
		{"ingress service name and number", fmt.Sprintf(ingress, "web", 80), 0, "0 broken"},
		{"unknown named port", fmt.Sprintf(ingress, "metrics", 80), 1, ".spec.defaultBackend.service.port.name"},
		{"targetPort is not the service port", fmt.Sprintf(ingress, "web", 8080), 1, ".spec.rules[0].http.paths[0].backend.service.port.number"},
		{"listener and service port", fmt.Sprintf(route, "{name: edge, sectionName: https, port: 443}", 80), 0, "0 broken"},
		{"missing listener", fmt.Sprintf(route, "{name: edge, sectionName: typo}", 80), 1, ".spec.parentRefs[0].sectionName"},
		{"listener and port must match one member", fmt.Sprintf(route, "{name: edge, sectionName: https, port: 80}", 80), 1, ".spec.listeners"},
		{"backend port", fmt.Sprintf(route, "{name: edge}", 8080), 1, ".spec.rules[0].backendRefs[0].port"},
		{"service parent uses service ports", fmt.Sprintf(route, "{group: '', kind: Service, name: backend, sectionName: web, port: 80}", 80), 0, "0 broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, diag := runCLI(resources+tc.input, "check", "-f", "-")
			if code != tc.code || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, output %s%s", code, out, diag)
			}
		})
	}
}

func TestORMCheckConfigMapKeySources(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const manifests = `apiVersion: v1
kind: ConfigMap
metadata: {name: config}
data: {plain: text}
binaryData: {binary: YQ==}
---
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
    - name: app
      image: app
      env: [{name: VALUE, valueFrom: {configMapKeyRef: {name: config, key: %s}}}]
  volumes:
    - name: files
      configMap: {name: config, items: [{key: %s, path: one}]}
    - name: projected
      projected: {sources: [{configMap: {name: config, items: [{key: binary, path: two}]}}]}
`
	for _, tc := range []struct {
		env, volume string
		code        int
		want        string
	}{
		{"plain", "binary", 0, "0 broken"},
		{"binary", "binary", 1, "MISSING KEY"},
		{"plain", "missing", 1, ".spec.volumes[0].configMap.items[0].key"},
	} {
		code, out, diag := runCLI(fmt.Sprintf(manifests, tc.env, tc.volume), "check", "-f", "-")
		if code != tc.code || !strings.Contains(out, tc.want) {
			t.Fatalf("%s/%s: exit %d, output %s%s", tc.env, tc.volume, code, out, diag)
		}
	}
}

func TestORMCheckOperatorMemberSelection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "custom.yaml", "Resource", "operator-route", `entity:
  name: OperatorRoute
  source: {apiVersion: routing.example/v1, kind: OperatorRoute}
  associations:
    - name: destination
      many-to-one: {entity: Service}
      join:
        via: objectRef
        path: .spec.dest
        defaults: {kind: Service}
        selects: {refKey: .requested, collection: .spec.ports, memberKey: .port}
`)
	const manifest = `apiVersion: routing.example/v1
kind: OperatorRoute
metadata: {name: web}
spec: {dest: {name: backend, requested: 443}}
`
	const svc = `---
apiVersion: v1
kind: Service
metadata: {name: backend}
spec: {ports: [{name: web, port: %d}]}
`
	for _, tc := range []struct{ port, code int }{{443, 0}, {80, 1}} {
		code, out, diag := runCLI(manifest+fmt.Sprintf(svc, tc.port), "check", "-f", "-")
		if code != tc.code || tc.code != 0 && !strings.Contains(out, ".spec.dest.requested") {
			t.Fatalf("%d: exit %d, output %s%s", tc.port, code, out, diag)
		}
	}
	policy := testutil.WriteFile(t, t.TempDir(), "policy.yaml", "provides: [{apiVersion: v1, kind: Service, metadata: {name: backend}}]\n")
	if code, out, diag := runCLI(manifest, "check", "-f", "-", "--policy", policy); code != 2 || !strings.Contains(out, "UNCHECKED") {
		t.Fatalf("unknown projected ports: exit %d, output %s%s", code, out, diag)
	}
}

func TestORMCheckSelectedNamespaceAndPolicyFile(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "app/deploy.yaml", "apiVersion: v1\nkind: Pod\nmetadata: {name: web, namespace: demo}\n")
	policy := testutil.WriteFile(t, dir, "config/policy.yaml", "provides: [{apiVersion: v1, kind: Secret, metadata: {name: external, namespace: demoo}}]\n")
	args := []string{"check", "-f", dir, "--policy", policy, "-n"}
	if code, out, diag := runCLI("", append(args, "demo")...); code != 0 || !strings.Contains(out, "0 broken") {
		t.Fatalf("selected policy: exit %d, output %s%s", code, out, diag)
	}
	if code, out, diag := runCLI("", append(args, "demoo")...); code != 2 || !strings.Contains(diag, "demoo") {
		t.Fatalf("empty namespace: exit %d, output %s%s", code, out, diag)
	}
	unrelated := testutil.WriteFile(t, dir, "other/policy.yaml", "unexpected: file\n")
	if code, out, diag := runCLI("", append(args, "demo")...); code != 2 || !strings.Contains(diag, filepath.Base(unrelated)) {
		t.Fatalf("unrelated YAML: exit %d, output %s%s", code, out, diag)
	}
}
