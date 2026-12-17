package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMGatewayListenerJoins(t *testing.T) {
	const file = "testdata/route-branches.yaml"
	f := newRelationFixture(t, file, "gateway.networking.k8s.io")
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const names = "SELECT r.name AS route, s.name AS cert "
	const forward = "FROM HTTPRoute r JOIN Gateway g VIA r.parents "
	const order = " ORDER BY route,cert"
	for _, tc := range []struct{ expr, rows string }{
		{forward + "JOIN g.tls-certificates s", "admin admin-tls\nshop shop-tls"},
		{forward + "JOIN Secret s VIA g.tlsCertificates", "admin admin-tls\nshop shop-tls"},
		{forward + "LEFT JOIN g.tls-certificates s", "admin admin-tls\nplain <none>\nshop shop-tls"},
		{forward + "LEFT JOIN g.tls-certificates s ON s.name = 'shop-tls'", "admin <none>\nplain <none>\nshop shop-tls"},
		{"FROM Secret s JOIN s.Gateway_tls-certificates g JOIN g.HTTPRoute_parents r", "admin admin-tls\nshop shop-tls"},
		{"FROM Secret s JOIN s.Gateway_tlsCertificates g JOIN g.HTTPRoute_parents r", "admin admin-tls\nshop shop-tls"},
	} {
		args := []string{"query", names + tc.expr + order, "--flat", "-A"}
		testutil.CheckRows(t, f.success("", args...), "route cert\n"+tc.rows)
		testutil.CheckRows(t, f.success("", append(args, "--offline", "-f", file)...), "route cert\n"+tc.rows)
	}
}

func TestORMComposedGatewayListenerJoin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "route.yaml", "Resource", "httproute.gateway.networking.k8s.io.v1", `entity:
  name: HTTPRoute
  source: {apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute}
  associations:
    - name: gateway
      many-to-one: {entity: Gateway}
      join: {via: objectRef, path: '.spec.parentRefs[*]', defaults: {group: gateway.networking.k8s.io, kind: Gateway}, selects: {refKey: .sectionName, collection: .spec.listeners, memberKey: .name}}
    - name: certificates
      many-to-many: {entity: Secret}
      inverse: certificateRoutes
      join: {via: relationPath, steps: [gateway, tls-certificates]}`)
	for _, expr := range []string{"FROM HTTPRoute r JOIN r.certificates s", "FROM Secret s JOIN s.certificateRoutes r"} {
		args := []string{"query", "SELECT r.name AS route,s.name AS cert " + expr + " ORDER BY route", "--flat", "-A", "-f", "testdata/route-branches.yaml"}
		testutil.CheckRows(t, hierarchyCLI(t, "", args...), "route cert\nadmin admin-tls\nshop shop-tls")
	}
}

func TestORMJoinKeepsLoggingDomain(t *testing.T) {
	const fixture = "testdata/logging-debug.yaml"
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	for _, path := range []string{
		"FROM Logging l JOIN l.flows f JOIN f.global-outputs o",
		"FROM ClusterOutput o JOIN o.Flow_global-outputs f JOIN f.Logging_flows l",
	} {
		query := "SELECT l.name AS logging, o.namespace AS output " + path + " WHERE f.name='web' ORDER BY logging,output"
		testutil.CheckRows(t, hierarchyCLI(t, "", "query", query, "--flat", "-A", "-f", fixture), "logging output\nmain ops\nsecond other-ops")
	}
}

func TestORMNamedJoinOn(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const input = `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: Node, metadata: {name: worker-a}}
- {apiVersion: v1, kind: Node, metadata: {name: worker-b}}
- {apiVersion: v1, kind: Pod, metadata: {name: a}, spec: {nodeName: worker-a}}
- {apiVersion: v1, kind: Pod, metadata: {name: b}, spec: {nodeName: worker-b}}
- {apiVersion: v1, kind: Pod, metadata: {name: pending}}
`
	for _, tc := range []struct{ join, rows string }{
		{"LEFT JOIN p.node n ON n.name='worker-a'", "a worker-a\nb <none>\npending <none>"},
		{"INNER JOIN Node n VIA p.node ON n.name='worker-a'", "a worker-a"},
		{"LEFT JOIN Node n VIA p.candidateNodes ON p.name='a' AND n.name='worker-a'", "a worker-a\nb <none>\npending <none>"},
		{"JOIN Node n ON n.name='worker-a'", "a worker-a\nb worker-a\npending worker-a"},
	} {
		query := "SELECT p.name AS pod,n.name AS node FROM Pod p " + tc.join + " ORDER BY pod,node"
		testutil.CheckRows(t, hierarchyCLI(t, input, "query", query, "--flat", "-f", "-"), "pod node\n"+tc.rows)
	}
	tree := hierarchyCLI(t, input, "query", "FROM Pod p LEFT JOIN p.node n ON n.name='worker-a' ORDER BY p.name", "-f", "-")
	for _, name := range []string{"Node/worker-a", "Pod/default/a", "Pod/default/b", "Pod/default/pending"} {
		if strings.Count(tree, name) != 1 {
			t.Fatalf("expected one %s in:\n%s", name, tree)
		}
	}
	if strings.Contains(tree, "worker-b") {
		t.Fatal(tree)
	}
}
