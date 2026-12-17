package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestInferredRelationsAboveAndBelowSelectedPod(t *testing.T) {
	for _, offline := range []bool{true, false} {
		f := newRelationFixture(t, "testdata/virtual.yaml", "apps")
		args := []string{"po/web", "-n", "demo", "--view", "pod/node"}
		if offline {
			args = append(args, "--offline", "-f", "testdata/virtual.yaml")
		}
		for _, names := range []string{"deploy,secrets,configmaps", "configmaps,po,secret,deployments,deploy"} {
			out := f.success("", append(args, "--relations", names)...)
			testutil.CheckRows(t, out, `NAMESPACE NAME RELATION NODE HOSTIP
demo Deployment/web
└── Pod/web replicasets → pods worker <none>
├── ConfigMap/config env-configmap
└── Secret/auth import-secret`)
		}
		if offline && len(f.requests) != 0 {
			t.Fatal(f.requests)
		}
	}
}

func TestInferredRelationsKeepAnchorsAndIndependentParents(t *testing.T) {
	f := newAPIFixture(t)
	args := []string{"--offline", "-f", "testdata/query.yaml", "-n", "demo"}
	out := f.success("", append(args, "pods", "-l", "app=db", "--relations", "sts,deploy,secrets,cert", "--view", "cert/cn")...)
	for _, want := range []string{"StatefulSet/db", "Pod/db-0", "Secret/db-auth", "Secret/db-tls", "Certificate/db-cert", "db.example.test"} {
		if strings.Count(out, want) != 1 {
			t.Fatalf("expected %s once in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Pod/db-1") || strings.Contains(out, "Deployment/") {
		t.Fatal(out)
	}
	testutil.CheckRows(t, f.success("", append(args, "po/orphan", "--relations", "sts,deploy", "--view", "name")...),
		"NAMESPACE NAME RELATION\ndemo Pod/orphan")
	out = f.success("", append(args, "secret/db-tls", "--relations", "pods,cert", "--view", "name")...)
	for _, parent := range []string{"Pod/db-0", "Pod/db-1", "Certificate/db-cert"} {
		if !strings.Contains(out, parent+"\n") {
			t.Fatal(out)
		}
	}
	if strings.Count(out, "Secret/db-tls") != 3 {
		t.Fatal(out)
	}
	for _, flags := range [][]string{{"--relations="}, {"--relations", "secret,,cm"}, {"--relations", "unregistered"}, {"--relations", "secrets", "--query", "pods -> secrets"}} {
		code, out, msg := f.run("", append(append(args, "pod"), flags...)...)
		if code == 0 || out != "" || !strings.Contains(msg, "relations") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", flags, code, out, msg)
		}
	}
	if len(f.requests) != 0 {
		t.Fatal(f.requests)
	}
}

func TestNamedCiliumRelations(t *testing.T) {
	const file = "testdata/cilium-connections.yaml"
	for _, mode := range []string{"api", "offline"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "cilium.io/v2")
			run := func(start string, flags ...string) string {
				t.Helper()
				args := []string{start, "-n", "shop"}
				if mode == "offline" {
					args = append(args, "--offline", "-f", file)
				}
				return f.success("", append(args, flags...)...)
			}
			const checkout = "ciliumnetworkpolicy/checkout"
			kinds := "pods"
			if mode == "offline" {
				kinds = "endpoints,pods"
			}
			tree := run(checkout, "--relations", kinds, "--view", "connections")
			for _, match := range []string{"Pod/shop/checkout-0", "Pod/shop/frontend-0", "Pod/kube-system/dns-0"} {
				if strings.Count(tree, match) != 1 {
					t.Fatalf("expected one selector row for %s:\n%s", match, tree)
				}
			}
			if strings.Count(tree, "Pod/") != 3 || !strings.Contains(tree, "Policy subject") || strings.Count(tree, "Rule peer") != 2 {
				t.Fatalf("unexpected additional rows or relation labels:\n%s", tree)
			}
			if mode == "api" && (f.requestCount("/namespaces/shop/pods?") != 2 || f.requestCount("/namespaces/kube-system/pods?") != 1) {
				t.Fatalf("view and relation should share the selector's LIST: %v", f.requests)
			}
			tree = run(checkout, "--relations", "@selected-endpoints", "--view", "connections")
			if strings.Count(tree, "Pod/") != 1 || !strings.Contains(tree, "Pod/shop/checkout-0") || strings.Contains(tree, "Rule peer") {
				t.Fatal(tree)
			}
			const policy = "ciliumnetworkpolicy/advanced"
			const both = `NAMESPACE NAME RELATION
shop CiliumNetworkPolicy/advanced
├── Pod/checkout-0 Policy subject (spec.endpointSelector) | Rule peer (spec.egress[0].toEndpoints[0])
other └── Pod/frontend-remote Rule peer (spec.ingress[0].fromEndpoints[0])`
			for _, relations := range []string{"pods", "pods@peer-endpoints,@selected-endpoints,@peer-endpoints"} {
				testutil.CheckRows(t, run(policy, "--relations", relations, "--view", "name"), both)
			}
			testutil.CheckRows(t, run(policy, "--relations", "pods@peer-endpoints", "--view", "name"), `NAMESPACE NAME RELATION
shop CiliumNetworkPolicy/advanced
other ├── Pod/frontend-remote Rule peer (spec.ingress[0].fromEndpoints[0])
└── Pod/checkout-0 Rule peer (spec.egress[0].toEndpoints[0])`)
			tree = run(policy, "--relations", "@selected-endpoints,containers", "--view", "connections,container/image")
			if strings.Count(tree, "Pod/") != 1 || strings.Count(tree, "Container/app") != 1 || !strings.Contains(tree, "example/app") {
				t.Fatalf("selected Pod should retain its child view:\n%s", tree)
			}
			tree = run(checkout, "--relations", "pods", "--view", "connections", "--show-relation-names=false")
			if strings.Contains(tree, "RELATION") || strings.Count(tree, "Pod/") != 3 {
				t.Fatalf("compact tree lost selector placement:\n%s", tree)
			}
			if mode == "offline" && len(f.requests) != 0 {
				t.Fatal(f.requests)
			}
		})
	}
}

func TestReverseAndAmbiguousRelationNames(t *testing.T) {
	f := newAPIFixture(t)
	args := []string{"pod/dns-0", "--offline", "-f", "testdata/cilium-connections.yaml", "--view", "name"}
	testutil.CheckRows(t, f.success("", append(args, "--query", "pods <- cnp", "--show-relation-names")...), `NAMESPACE NAME RELATION
kube-system Pod/dns-0
shop └── CiliumNetworkPolicy/checkout ← Rule peer (spec.egress[0].toEndpoints[0])`)
	testutil.CheckRows(t, f.success("", append(args, "--relations", "cnp@peer-endpoints")...), `NAMESPACE NAME RELATION
shop CiliumNetworkPolicy/checkout
kube-system └── Pod/dns-0 Rule peer (spec.egress[0].toEndpoints[0])`)
	for entry, want := range map[string]string{"@peer-endpoints": "ambiguous", "cnp@unknown": "no direct relation", "pods@": "invalid --relations"} {
		code, out, msg := f.run("", append(args, "--relations", entry)...)
		if code == 0 || out != "" || !strings.Contains(msg, want) {
			t.Errorf("%s: exit %d, output %q, error %q", entry, code, out, msg)
		}
	}
	if len(f.requests) != 0 {
		t.Fatal(f.requests)
	}
}

func TestNamedCustomSelfRelation(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "links.yaml", "Resource", "configmap.v1", `resource: {apiVersion: v1, kind: ConfigMap}
relations:
  - id: next
    label: Next revision
    via: nameRef
    path: .data.next
    to: {apiVersion: v1, kind: ConfigMap}`)
	const files = `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: ConfigMap, metadata: {name: first}, data: {next: second}}
- {apiVersion: v1, kind: ConfigMap, metadata: {name: second}, data: {next: first}}
`
	testutil.CheckRows(t, f.success(files, "cm", "--offline", "-f", "-", "--relations", "@next", "--view", "name"), `NAMESPACE NAME RELATION
default ConfigMap/first
└── ConfigMap/second Next revision
default ConfigMap/second
└── ConfigMap/first Next revision`)
}
