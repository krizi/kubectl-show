package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestCiliumIngressEntities(t *testing.T) {
	const file = "testdata/cilium-ingress.yaml"
	const policy = "ciliumnetworkpolicy/web"
	for _, mode := range []string{"offline", "api"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "cilium.io/v2")
			run := func(args ...string) string {
				t.Helper()
				if mode == "offline" {
					args = append(args, "--offline", "-f", file)
				}
				return f.success("", args...)
			}
			tree := run(policy, "-n", "shop", "--relations", "endpoints,pods", "--view", "connections")
			flat := strings.Join(strings.Fields(tree), " ")
			for _, branch := range []string{
				"ingress[0] ALLOW entity/ingress | entity/host | entity/remote-node → shop/endpoints[app=web] 8080/TCP",
				"fromEntities[0] ingress — Cilium Envoy (reserved:ingress) │ │ ├── CiliumNode/worker-a Ingress listener │ │ └── CiliumNode/worker-b Ingress listener",
				"fromEntities[1] host — local host of each selected endpoint │ └── fromEntities[2] remote-node — other nodes in connected clusters",
				"fromEndpoints[0] │ └── Pod/shop/frontend-0 Rule peer",
				"ingress[2] NO MATCH entity/none",
				"fromNodes[0] └── Node/worker-a Node selector",
			} {
				if !strings.Contains(flat, branch) {
					t.Errorf("missing branch %q:\n%s", branch, tree)
				}
			}
			if strings.Count(tree, "CiliumNode/") != 2 || strings.Count(tree, "Pod/") != 2 ||
				strings.Contains(tree, "other-frontend") || strings.Contains(tree, "worker-c") {
				t.Fatalf("unexpected selector targets:\n%s", tree)
			}
			tree = run("ciliumclusterwidenetworkpolicy/edges", "--relations", "@ingress-listeners", "--view", "connections")
			for row, want := range map[string]int{
				"ingressDeny[0]": 1, "egress[0]": 1, "fromEntities[0] ingress": 1,
				"toEntities[1] ingress": 1, "192.0.2.10, 2001:db8::10": 2, "2001:db8::11": 2, "CiliumNode/worker-b": 2,
			} {
				if strings.Count(tree, row) != want {
					t.Errorf("expected %d occurrences of %q:\n%s", want, row, tree)
				}
			}
			if mode == "api" && f.requestCount("/ciliumnodes?") != 2 {
				t.Errorf("expected one listener LIST per invocation, also for repeated rules: %v", f.requests)
			}
			reverse := []string{"--query", "ciliumnodes <- ciliumnetworkpolicies", "--show-relation-names", "--view", "name"}
			testutil.CheckRows(t, run(append([]string{"ciliumnode/worker-b", "-n", "shop"}, reverse...)...), `NAMESPACE NAME RELATION
- CiliumNode/worker-b
shop └── CiliumNetworkPolicy/web ← Ingress listener (spec.ingress[0].fromEntities[0])`)
			if tree := run(append([]string{"ciliumnode/worker-c", "-n", "shop"}, reverse...)...); strings.Contains(tree, "CiliumNetworkPolicy/") {
				t.Fatal(tree)
			}
			if mode == "offline" && len(f.requests) != 0 {
				t.Fatal(f.requests)
			}
		})
	}
}

func TestCiliumIngressListenerLookupUnavailable(t *testing.T) {
	objects := newRelationFixture(t, "testdata/cilium-ingress.yaml", "cilium.io/v2")
	f := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apis/cilium.io/v2/ciliumnodes" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		objects.server.Config.Handler.ServeHTTP(w, r)
	})
	out := f.success("", "ciliumnetworkpolicy/web", "-n", "shop", "--view", "connections")
	if !strings.Contains(out, "<unresolved: access denied while resolving CiliumNode>") || !strings.Contains(out, "Pod/shop/frontend-0") {
		t.Fatal(out)
	}
	count := f.requestCount("/ciliumnodes?")
	out = f.success("", "ciliumnetworkpolicy/web", "-n", "shop", "--column", "action,connection,ports")
	if !strings.Contains(out, "entity/ingress") || f.requestCount("/ciliumnodes?") != count {
		t.Fatalf("compact rule descriptions should use only the policy:\n%s", out)
	}
	const snapshot = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: local, namespace: shop}
spec:
  endpointSelector: {}
  ingress: [{fromEntities: [host, ingress, remote-node]}]
`
	out = f.success(snapshot, "cnp/local", "--offline", "-f", "-", "--view", "connections")
	if !strings.Contains(strings.Join(strings.Fields(out), " "), "fromEntities[1] ingress — Cilium Envoy (reserved:ingress) │ └── <no matches>") ||
		strings.Contains(out, "CiliumNode/") {
		t.Fatalf("a policy-only snapshot should retain the ingress identity:\n%s", out)
	}
}

func TestCiliumPolicyConnections(t *testing.T) {
	f := newAPIFixture(t)
	const file = "testdata/cilium-connections.yaml"
	cnp := f.success("", "cnp/checkout", "--view", "connections", "--offline", "-f", file)
	testutil.CheckRows(t, cnp, `NAMESPACE NAME ACTION FROM → TO PORTS / FILTERS
shop checkout
├── endpointSelector
│ └── Pod/shop/checkout-0
├── ingress[0] ALLOW shop/endpoints[app=frontend] → shop/endpoints[app=checkout] 8080/TCP HTTP[GET /ready] | metrics/TCP
│ └── fromEndpoints[0]
│ └── Pod/shop/frontend-0
├── ingress[1] NO MATCH <no peers> → shop/endpoints[app=checkout] 9000/ANY
├── ingressDeny[0] DENY 192.0.2.0/24 except 192.0.2.8/32 → shop/endpoints[app=checkout] all
├── egress[0] ALLOW shop/endpoints[app=checkout] → endpoints[k8s-app=kube-dns,k8s:io.kubernetes.pod.namespace=kube-system] 53/UDP
│ └── toEndpoints[0]
│ └── Pod/kube-system/dns-0
├── egress[1] ALLOW shop/endpoints[app=checkout] → dns/*.example.org 443/TCP
├── egress[2] ALLOW shop/endpoints[app=checkout] → svc/billing/ledger all
└── egress[3] ALLOW shop/endpoints[app=checkout] → any peer 8000-8010/ANY`)

	ccnp := f.success("", "ccnp/hosts", "--column", "action,connection,ports", "--offline", "-f", file)
	testutil.CheckRows(t, ccnp, `NAME ACTION FROM → TO PORTS / FILTERS
hosts
├── specs[0]
│ └── ingressDeny[0] DENY entity/world → nodes[role=edge] 22/TCP
└── specs[1]
├── ingress[0] NO MATCH <no peers> → endpoints[*] -
├── ingress[1] ALLOW endpoints[*] → endpoints[*] all
├── egress[0] ALLOW endpoints[*] → nodes[zone In ["east","west"]] ICMP/IPv6/EchoRequest
└── egressDeny[0] DENY endpoints[*] → cidrGroup/untrusted all`)
}

func TestCiliumSelectorRelations(t *testing.T) {
	const file = "testdata/cilium-connections.yaml"
	for _, mode := range []string{"api", "offline"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "cilium.io/v2")
			run := func(args ...string) string {
				t.Helper()
				if mode == "offline" {
					args = append(args, "--offline", "-f", file)
				}
				return f.success("", args...)
			}
			const policy = "ciliumnetworkpolicy/advanced"
			tree := strings.Join(strings.Fields(run(policy, "-n", "shop", "--view", "connections")), " ")
			for _, path := range []string{
				"endpointSelector │ └── Pod/shop/checkout-0",
				"fromEndpoints[0] │ │ └── Pod/other/frontend-remote",
				"fromEndpoints[1] │ │ └── <no matches>",
				"fromEndpoints[2] │ └── <unresolved: reserved:world>",
				"toEndpoints[0] │ └── Pod/shop/checkout-0",
				"fromCIDRSet[0] │ └── cidrGroupSelector │ └── CiliumCIDRGroup/untrusted",
				"toServices[0] │ └── selector │ └── Service/billing/ledger",
				"toServices[1] └── selector ├── Service/billing/ledger └── Service/shop/ledger",
			} {
				if !strings.Contains(tree, path) {
					t.Errorf("missing selector branch %q in %s", path, tree)
				}
			}
			if mode == "api" && (f.requestCount("/api/v1/namespaces?") != 1 || !f.requested("/namespaces/other/pods?")) {
				t.Errorf("expected a namespace label lookup and a scoped Pod LIST: %v", f.requests)
			}
			testutil.CheckRows(t, run(policy, "-n", "shop", "--query", "ciliumnetworkpolicy -> pods", "--view", "name"), `NAMESPACE NAME
shop CiliumNetworkPolicy/advanced
├── Pod/checkout-0
other └── Pod/frontend-remote`)
			testutil.CheckRows(t, run("pod/frontend-remote", "-n", "other", "--query", "pods <- ciliumnetworkpolicy", "--view", "name"), `NAMESPACE NAME
other Pod/frontend-remote
shop └── CiliumNetworkPolicy/advanced`)
			testutil.CheckRows(t, run("pod/checkout-else", "-n", "other", "--query", "pods <- ciliumnetworkpolicy", "--view", "name"), `NAMESPACE NAME
other Pod/checkout-else`)
			cluster := strings.Join(strings.Fields(run("ciliumclusterwidenetworkpolicy/hosts", "--view", "connections")), " ")
			if !strings.Contains(cluster, "specs[0] │ ├── nodeSelector │ │ └── Node/edge-1") ||
				!strings.Contains(cluster, "specs[1] ├── endpointSelector") ||
				!strings.Contains(cluster, "toNodes[0] │ └── Node/edge-1") ||
				strings.Contains(cluster, "Node/core-0") || strings.Count(cluster, "Pod/other/frontend-remote") != 2 {
				t.Errorf("wrong clusterwide selector groups: %s", cluster)
			}
			if mode == "offline" && len(f.requests) != 0 {
				t.Fatalf("offline read made API requests: %v", f.requests)
			}
		})
	}
}

func TestCiliumSelectorConjunctionsAndNamespaceNames(t *testing.T) {
	const policy = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: lookup, namespace: shop}
spec:
  endpointSelector: {matchLabels: {app: checkout, 'k8s:app': frontend}}
  ingress:
    - fromEndpoints:
        - matchLabels:
            k8s:io.cilium.k8s.namespace.labels.kubernetes.io/metadata.name: kube-system
            k8s-app: kube-dns
            io.cilium.k8s.policy.serviceaccount: default
  egress:
    - toEndpoints:
        - matchExpressions:
            - {key: 'any:io.kubernetes.pod.namespace', operator: NotIn, values: [shop, other]}
            - {key: k8s-app, operator: Exists}
`
	f := newAPIFixture(t)
	out := f.success(policy, "cnp/lookup", "--offline", "-f", "testdata/cilium-connections.yaml", "-f", "-", "--view", "connections")
	rows := strings.Join(strings.Fields(out), " ")
	if !strings.Contains(rows, "endpointSelector │ └── <no matches>") ||
		!strings.Contains(rows, "fromEndpoints[0] │ └── Pod/kube-system/dns-0") ||
		!strings.Contains(rows, "toEndpoints[0] └── Pod/kube-system/dns-0") || strings.Count(rows, "Pod/") != 2 {
		t.Fatalf("unexpected selector matches:\n%s", out)
	}
}

func TestSelectorRowsUseTheTargetVersionAndRenderer(t *testing.T) {
	f := newRelationFixture(t, "testdata/route-branches.yaml", "gateway.networking.k8s.io")
	testutil.WriteManifest(t, f.views, "pod.yaml", "Resource", "pod.v1", `resource: {apiVersion: v1, kind: Pod}
render: '{{.Resource.metadata.name}} ({{(index .Resource.spec.containers 0).image}})'`)
	testutil.WriteView(t, f.views, "backends.yaml", "v1", "Service", "backends", "rows: [{selectorMatches: pods}]")
	testutil.CheckRows(t, f.success("", "svc/web", "--view", "backends", "-n", "demo"), `NAMESPACE NAME
demo web
└── selector
└── web-0 (nginx)`)

	const older = `apiVersion: cilium.io/v2alpha1
kind: CiliumCIDRGroup
metadata: {name: legacy, labels: {trust: external}}
---
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: select-group, namespace: demo}
spec:
  endpointSelector: {}
  ingress: [{fromCIDRSet: [{cidrGroupSelector: {matchLabels: {trust: external}}}]}]
`
	out := f.success(older, "cnp/select-group", "--offline", "-f", "-", "--view", "connections")
	if !strings.Contains(out, "CiliumCIDRGroup/legacy") {
		t.Fatalf("selector lost its v2alpha1 target:\n%s", out)
	}
}

// These use the embedded catalog only. Namespace, group and owner information
// make similarly named objects in the same fixture meaningful negative cases.
func TestOfflineOperatorRelations(t *testing.T) {
	f := newAPIFixture(t)
	for _, tc := range []struct {
		start, query  string
		want, exclude []string
	}{
		{"httproute/site", "gatewayclasses <- gateways <- httproutes -> services", []string{"GatewayClass/cilium", "Gateway/edge", "HTTPRoute/site", "Service/mesh", "Service/web"}, []string{"other-web"}},
		{"gatewayclass/cilium", "gatewayclasses -> ciliumgatewayclassconfigs", []string{"CiliumGatewayClassConfig/network"}, nil},
		{"cnp/clients", "cnp -> ciliumcidrgroups", []string{"CiliumNetworkPolicy/clients", "CiliumCIDRGroup/trusted"}, nil},
		{"prometheus/central", "prometheuses -> servicemonitors -> services", []string{"Prometheus/central", "ServiceMonitor/services", "Service/other-web"}, []string{"unselected", "Service/web"}},
		{"service/other-web", "services <- servicemonitors <- prometheuses", []string{"ServiceMonitor/services", "Prometheus/central"}, nil},
		{"smon/everywhere", "smon -> services", []string{"Service/web", "Service/other-web"}, []string{"Service/mesh"}},
		{"application/payments", "applicationsets -> applications -> appprojects", []string{"ApplicationSet/apps", "Application/payments", "AppProject/default"}, nil},
		{"service/web", "services <- applications", []string{"Application/payments"}, []string{"Application/remote"}},
		{"secret/credentials", "secrets <- externalsecrets -> clustersecretstores", []string{"ExternalSecret/credentials", "ClusterSecretStore/vault"}, []string{"manifest-target"}},
		{"externalsecret/manifest-target", "externalsecrets -> secrets", []string{"ExternalSecret/manifest-target"}, []string{"── Secret/manifest-target"}},
		{"output/local", "outputs <- flows", []string{"Output/local", "Flow/app-log"}, nil},
		{"pv/disk", "replicas.longhorn.io -> volumes.longhorn.io -> pv", []string{"Replica/replica-1", "Volume/data", "PersistentVolume/disk"}, nil},
		{"node/worker", "nodes <- nodes.longhorn.io", []string{"longhorn-system", "Node/worker"}, nil},
		{"l2advertisement/all", "l2advertisements -> ipaddresspools", []string{"IPAddressPool/public", "IPAddressPool/private"}, nil},
		{"l2advertisement/selected", "l2advertisements -> ipaddresspools", []string{"IPAddressPool/public"}, []string{"private"}},
		{"backups.velero.io/archive", "restores -> backups.velero.io -> bsl", []string{"Restore/latest", "Backup/archive", "BackupStorageLocation/bucket"}, []string{"longhorn-system"}},
	} {
		t.Run(tc.start+" "+tc.query, func(t *testing.T) {
			out := f.success("", "--offline", "-f", "testdata/operator-relations.yaml", tc.start, "--query", tc.query, "--view", "name")
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in\n%s", want, out)
				}
			}
			for _, unwanted := range tc.exclude {
				if strings.Contains(out, unwanted) {
					t.Errorf("unexpected %q in\n%s", unwanted, out)
				}
			}
		})
	}
	code, _, diagnostic := f.run("", "--offline", "-f", "testdata/operator-relations.yaml", "backups")
	if code == 0 || !strings.Contains(diagnostic, "Backup.v1.velero.io") || !strings.Contains(diagnostic, "Backup.v1beta2.longhorn.io") {
		t.Errorf("colliding Backup kinds: exit %d, %s", code, diagnostic)
	}
	if len(f.requests) != 0 {
		t.Fatalf("offline commands contacted the cluster: %v", f.requests)
	}
}
