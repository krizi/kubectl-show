package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMImplicitAssociationPaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "unavailable"))
	const input = `apiVersion: v1
kind: Node
metadata:
  name: worker
  labels:
    zone: west
---
apiVersion: v1
kind: Pod
metadata:
  name: assigned
spec:
  nodeName: worker
  containers:
    - name: app
      image: sample
---
apiVersion: v1
kind: Pod
metadata:
  name: pending
---
apiVersion: v1
kind: Pod
metadata:
  name: dangling
spec:
  nodeName: missing
`
	query := func(q string) string {
		t.Helper()
		return strings.Join(strings.Fields(hierarchyCLI(t, input, "query", q, "--offline", "--flat", "-f", "-")), " ")
	}
	const projection = "SELECT p.name AS pod,p.node.name AS node FROM Pod p"
	const filter = " WHERE p.node.name='worker' ORDER BY p.node.name"
	explicit := query("SELECT p.name AS pod,n.name AS node FROM Pod p JOIN p.node n")
	if got := query(projection); got != explicit || got != "pod node assigned worker" {
		t.Fatalf("implicit %q, explicit %q", got, explicit)
	}
	for _, tc := range []struct{ q, want string }{
		{projection + filter, explicit},
		{"FROM Pod p" + filter, "p Pod/default/assigned"},
		{"SELECT p.name FROM Pod p WHERE p.node.name IS NULL", "name"},
		{"SELECT p.node.labels.zone AS zone,count(*) AS pods FROM Pod p GROUP BY p.node.labels.zone HAVING count(p.node.name)>0 ORDER BY p.node.name", "zone pods west 1"},
		{"SELECT c.pod.node.name AS host FROM Container c", "host worker"},
		{"SELECT c.name,p.node.name AS host FROM Container c JOIN c.pod p", "name host app worker"},
		{"SELECT p.name,n.name AS host FROM Pod p LEFT JOIN Node n ON n.name=p.node.name ORDER BY p.name", "name host assigned worker dangling <none> pending <none>"},
		{"SELECT p.name,n.name AS host FROM Pod p LEFT JOIN p.node n ON p.node.labels.zone='east' ORDER BY p.name", "name host assigned <none> dangling <none> pending <none>"},
		{"SELECT n.name,p.name AS pod FROM Node n LEFT JOIN Pod p ON p.node.name=n.name", "name pod worker assigned"},
		{"SELECT p.document.spec.nodeName AS host FROM Pod p WHERE p.metadata.name='dangling'", "host missing"},
		{"SELECT p.name FROM Pod p LEFT JOIN p.node n ON n.name='rejected' WHERE p.node.name='worker'", "name assigned"},
	} {
		if got := query(tc.q); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.q, got, tc.want)
		}
	}
	plan := hierarchyCLI(t, "", "explain", projection+filter, "--offline")
	if strings.Count(plan, "IMPLICIT INNER JOIN p.node") != 1 {
		t.Fatal(plan)
	}
	plan = hierarchyCLI(t, "", "explain", "SELECT p.node.name FROM Pod p JOIN p.node n", "--offline")
	if strings.Contains(plan, "IMPLICIT INNER JOIN") || !strings.Contains(plan, "JOIN p.node -> v1/Node") {
		t.Fatal(plan)
	}
	for _, tc := range []struct{ q, want string }{
		{"SELECT p.candidateNodes.name FROM Pod p", "to-many"},
		{"SELECT p.env-secret.name FROM Pod p", "use JOIN p.envSecret"},
		{"SELECT p.envSecret.name FROM Pod p", "use JOIN p.envSecret"},
		{"SELECT e.regarding.name FROM Event e", "VIA e.regarding"},
	} {
		code, _, diag := runCLI(input, "query", tc.q, "--offline", "-f", "-")
		if code == 0 || !strings.Contains(diag, tc.want) {
			t.Errorf("%s: exit %d: %s", tc.q, code, diag)
		}
	}
	testutil.WriteManifest(t, dir, "hosts.yaml", "View", "hosts", "query: "+projection)
	got := hierarchyCLI(t, input, "view", "hosts", "--offline", "--flat", "-f", "-")
	if strings.Join(strings.Fields(got), " ") != explicit {
		t.Fatal(got)
	}
}

func TestORMInverseAssociationNames(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	described := strings.Join(strings.Fields(hierarchyCLI(t, "", "describe", "Namespace", "--offline")), " ")
	for _, pair := range []string{"coreEvents CoreEvent", "events Event", "longhornBackups LonghornBackup", "veleroBackups Backup"} {
		if !strings.Contains(described, pair+" one-to-many") {
			t.Fatalf("missing %s in %s", pair, described)
		}
	}
	const overlay = `entity:
  name: Pod
  source:
    apiVersion: v1
    kind: Pod
  associations:
    - name: namespace
      many-to-one:
        entity: Namespace
      inverse: CoRe-Events
      join:
        via: nameRef
        path: .metadata.namespace`
	testutil.WriteManifest(t, dir, "collision.yaml", "Resource", "pod-override", overlay)
	for _, args := range [][]string{{"config", "validate"}, {"entities", "--offline"}} {
		if code, _, diag := runCLI("", args...); code == 0 || !strings.Contains(diag, "ambiguous association name Namespace.") || !strings.Contains(diag, "Pod.namespace") || !strings.Contains(diag, "Event.namespace") {
			t.Fatalf("%v: exit %d: %s", args, code, diag)
		}
	}
}

func TestORMServiceAccountPathNames(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	const input = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: runner
  generation: 2
---
apiVersion: v1
kind: Pod
metadata:
  name: job
  generation: 7
spec:
  serviceAccountName: runner
---
apiVersion: v1
kind: Pod
metadata:
  name: pending
  labels:
    account: runner
`
	for _, path := range []string{"p.serviceAccount", "p.service-account", `p."service-account"`} {
		q := "select p.name, " + path + ".name from pod p"
		out := hierarchyCLI(t, input, "query", q, "--offline", "-f", "-")
		testutil.CheckRows(t, out, "name name\njob runner")
	}
	q := `SELECT p.service-account.name FROM Pod p WHERE p.serviceAccount.name=p."service-account".name`
	plan := hierarchyCLI(t, "", "explain", q, "--offline")
	if strings.Count(plan, "IMPLICIT INNER JOIN p.serviceAccount ") != 1 {
		t.Fatal(plan)
	}
	q = "SELECT p.serviceAccount.name FROM Pod p JOIN p.service-account a"
	plan = hierarchyCLI(t, "", "explain", q, "--offline")
	if strings.Contains(plan, "IMPLICIT INNER JOIN") || !strings.Contains(plan, "JOIN p.serviceAccount -> v1/ServiceAccount AS a") {
		t.Fatal(plan)
	}
	// With an alias named account, the existing subtraction takes precedence.
	q = "SELECT p.metadata.generation-account.metadata.generation AS difference, coalesce(p.service-account.name, 19) AS fallback FROM Pod p JOIN p.serviceAccount account"
	out := hierarchyCLI(t, input, "query", q, "--offline", "--flat", "-f", "-")
	testutil.CheckRows(t, out, "difference fallback\n5 19")
	t.Run("catalog override and export", func(t *testing.T) {
		testutil.WriteManifest(t, dir, "pod.yaml", "Resource", "pod-override", `entity:
  name: Pod
  source:
    apiVersion: v1
    kind: Pod
  associations:
    - name: serviceAccount
      many-to-one:
        entity: ServiceAccount
      join:
        via: nameRef
        path: .metadata.labels.account`)
		check := func() {
			t.Helper()
			q := `SELECT p.name, p."service-account".name AS account FROM Pod p WHERE p.serviceAccount.name='runner'`
			testutil.CheckRows(t, hierarchyCLI(t, input, "query", q, "--offline", "-f", "-"), "name account\npending runner")
		}
		check()
		bundle := hierarchyCLI(t, "", "config", "validate", "-o", "yaml")
		catalogDir := t.TempDir()
		testutil.WriteFile(t, catalogDir, "bundle.yaml", bundle)
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", catalogDir)
		check()
	})
}
