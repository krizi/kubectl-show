package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

const routeBranchQuery = "httproute -> (gateway -> secret, svc -> pod -> container -> env)"

func TestRouteBranchesThroughAPIAndFiles(t *testing.T) {
	const file = "testdata/route-branches.yaml"
	const expected = `NAMESPACE NAME
demo HTTPRoute/shop
edge ├── Gateway/public
│ └── Secret/shop-tls
└── Service/web
└── Pod/web-0
└── Container/main
└── Env/PORT
demo HTTPRoute/plain
edge ├── Gateway/public
└── Service/web
└── Pod/web-0
└── Container/main
└── Env/PORT`
	for _, mode := range []string{"api", "offline"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "gateway.networking.k8s.io")
			args := []string{"--query", routeBranchQuery, "--view", "name", "-l", "suite=shop"}
			if mode == "offline" {
				// With only -f, select the root kind of the branched expression.
				args = append(args, "--offline", "-f", file)
			} else {
				args = append(args, "httproute", "-n", "demo")
			}
			testutil.CheckRows(t, f.success("", args...), expected)
			if mode == "offline" && len(f.requests) != 0 || f.requested("/secrets/admin-tls") {
				t.Fatalf("unexpected API requests: %v", f.requests)
			}
			if mode == "api" && f.requestCount("/namespaces/demo/pods?") != 1 {
				t.Fatalf("expected one Pod LIST for the shared Service: %v", f.requests)
			}
		})
	}
}

func TestRouteListenerSelections(t *testing.T) {
	const base = "testdata/route-branches.yaml"
	const resource = `apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: custom, namespace: demo}
spec:
  rules: [{backendRefs: [{name: web}]}]
  parentRefs: `
	const both = "Secret/shop-tls,Secret/admin-tls"
	for _, tc := range []struct{ refs, want string }{
		{"[{name: public, namespace: edge}]", both},
		{"[{name: public, namespace: edge, sectionName: shop-https}, {name: public, namespace: edge, sectionName: admin-https}]", both},
		{"[{name: public, namespace: edge, sectionName: http}, {name: public, namespace: edge}]", both},
		{"[{name: public, namespace: edge, sectionName: shop-https}, {name: public, namespace: elsewhere}, {group: '', kind: Service, name: public, namespace: edge}]", "Secret/shop-tls"},
		{"[{name: public, namespace: edge, sectionName: absent}]", ""},
		{"[{name: public, namespace: edge, sectionName: reports-https}]", ""},
		{"[{name: missing, namespace: edge}]", ""},
	} {
		f := newAPIFixture(t)
		out := f.success(resource+tc.refs, "httproute/custom", "--offline", "-f", base, "-f", "-", "--query", routeBranchQuery, "--view", "container/image,env/value")
		if !strings.Contains(out, "nginx") || !strings.Contains(out, "Env/PORT") || !strings.Contains(out, "80") {
			t.Errorf("%s: missing backend view data:\n%s", tc.refs, out)
		}
		for _, secret := range strings.Split(both, ",") {
			n := strings.Count(out, secret)
			if n > 1 || (n == 1) != strings.Contains(tc.want, secret) {
				t.Errorf("%s: wrong references for %s:\n%s", tc.refs, secret, out)
			}
		}
	}
}

func TestBranchSelectionAndReferenceDirection(t *testing.T) {
	const file = "testdata/route-branches.yaml"
	for _, tc := range []struct {
		start, query string
		want, absent []string
	}{
		{"gateway/public", "gateway -> secret", []string{"Secret/shop-tls", "Secret/admin-tls"}, nil},
		{"secret/admin-tls", "secret <- gateway <- httproute", []string{"HTTPRoute/admin"}, []string{"HTTPRoute/shop", "HTTPRoute/plain"}},
		{"secret/shop-tls", routeBranchQuery, []string{"HTTPRoute/shop", "Env/PORT"}, []string{"HTTPRoute/admin", "HTTPRoute/plain", "Secret/admin-tls"}},
		{"svc/web", routeBranchQuery, []string{"HTTPRoute/shop", "HTTPRoute/plain", "Secret/shop-tls", "Env/PORT"}, []string{"HTTPRoute/admin", "Secret/admin-tls"}},
		{"httproute/admin", "httproute -> (svc -> pod, gateway -> secret)", []string{"Gateway/public", "Secret/admin-tls"}, []string{"Service/web", "Secret/shop-tls"}},
		{"httproute/plain", "secret <- gateway <- httproute", nil, []string{"Secret/", "HTTPRoute/"}},
		{"httproute/shop", "httproute -> (gateway -> secret, svc -> (pod -> container, <- httproute))", []string{"Secret/shop-tls", "Container/main", "HTTPRoute/plain"}, []string{"Secret/admin-tls"}},
	} {
		t.Run(tc.start+" "+tc.query, func(t *testing.T) {
			f := newAPIFixture(t)
			out := f.success("", tc.start, "--offline", "-f", file, "--query", tc.query, "--view", "name")
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in\n%s", want, out)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(out, absent) {
					t.Errorf("unexpected %q in\n%s", absent, out)
				}
			}
		})
	}
	f := newRelationFixture(t, file, "gateway.networking.k8s.io")
	out := f.success("", "secrets", "-A", "-l", "site=admin", "--query", "secret <- gateway <- httproute", "--view", "name")
	testutil.CheckRows(t, out, "NAMESPACE NAME\ncerts Secret/admin-tls\nedge └── Gateway/public\ndemo └── HTTPRoute/admin")
	if f.requested("/secrets/shop-tls") {
		t.Fatalf("reverse lookup fetched an unrelated listener's secret: %v", f.requests)
	}
}

func TestBranchPreflight(t *testing.T) {
	for _, tc := range []struct{ query, view, diagnostic string }{
		{"httproute -> (gateway -> secret, svc -> )", "name", "expected a resource name"},
		{"httproute -> (gateway, svc", "name", "missing ')'"},
		{"httproute -> (gateway,,svc)", "name", "expected a resource name"},
		{"httproute -> gateway, svc", "name", "parentheses"},
		{"httproute -> (gateway, invented.example)", "name", "invented.example"},
		{routeBranchQuery, "svc/missing-view", "unknown layout"},
	} {
		f := newRelationFixture(t, "testdata/route-branches.yaml", "gateway.networking.k8s.io")
		code, out, diag := f.run("", "httproute", "-n", "demo", "--query", tc.query, "--view", tc.view)
		if code == 0 || out != "" || !strings.Contains(diag, tc.diagnostic) || f.requested("/namespaces/") {
			t.Errorf("%q: code=%d, out=%q, diagnostic=%q, requests=%v", tc.query, code, out, diag, f.requests)
		}
	}
}

func TestOfflineHiddenListenerSelection(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "entry.yaml", "Resource", "entry", `resource: {apiVersion: example.com/v1, kind: Entry}
relations:
  - id: gateway
    via: objectRef
    path: .spec.gateway
    defaults: {group: gateway.networking.k8s.io, kind: Gateway}
    to: {apiVersion: gateway.networking.k8s.io/v1, kind: Gateway}
    selects: {refKey: .section, collection: .spec.listeners, memberKey: .name}
  - {id: direct, via: nameRef, path: .spec.directSecret, explicitOnly: true, to: {apiVersion: v1, kind: Secret}}
`)
	const entry = `apiVersion: example.com/v1
kind: Entry
metadata: {name: shop, namespace: demo}
spec: {gateway: {name: public, namespace: edge, section: shop-https}}
`
	const file = "testdata/route-branches.yaml"
	out := f.success(entry, "entry/shop", "--offline", "-f", file, "-f", "-", "--query", "entry -> (secret, gateway)", "--view", "name")
	testutil.CheckRows(t, out, "NAMESPACE NAME\ndemo Entry/shop\nedge ├── Secret/shop-tls\nedge └── Gateway/public")
	out = f.success(entry, "secret/admin-tls", "--offline", "-f", file, "-f", "-", "--query", "secret <- entry", "--view", "name")
	testutil.CheckRows(t, out, "NAMESPACE NAME\ncerts Secret/admin-tls")
}
