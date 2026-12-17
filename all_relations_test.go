package main

import (
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestAllRelationsFollowsWorkloadsInBothDirections(t *testing.T) {
	const file = "testdata/virtual.yaml"
	for _, mode := range []string{"offline", "api"} {
		t.Run(mode, func(t *testing.T) {
			f := newRelationFixture(t, file, "apps")
			base := []string{"--all-relations", "-n", "demo"}
			if mode == "offline" {
				base = append(base, "--offline", "-f", file)
			}
			run := func(args ...string) string {
				t.Helper()
				return f.success("", append(base, args...)...)
			}
			testutil.CheckRows(t, run("deploy/web", "--max-depth", "1", "--view", "name"),
				"NAMESPACE NAME\ndemo Deployment/web\n└── ReplicaSet/web-rs")
			testutil.CheckRows(t, run("deploy/web", "--max-depth", "2", "--view", "name"),
				"NAMESPACE NAME\ndemo Deployment/web\n└── ReplicaSet/web-rs\n└── Pod/web")
			for _, anchor := range []string{"deploy/web", "secret/auth"} {
				out := run(anchor, "--column", "container/image")
				for _, value := range []string{"Deployment/web", "ReplicaSet/web-rs", "Pod/web", "Container/app", "Env/P_USER", "Secret/auth", "Node/worker", "web:1"} {
					if !strings.Contains(out, value) {
						t.Errorf("%s missing %s:\n%s", anchor, value, out)
					}
				}
				if strings.Index(out, "Deployment/web") > strings.Index(out, "Pod/web") {
					t.Errorf("owner below its Pod:\n%s", out)
				}
			}
			if out := run("pods", "-l", "tier=absent", "--view", "name"); out != "" {
				t.Errorf("empty selection: %s", out)
			}
			if mode == "offline" && len(f.requests) != 0 {
				t.Errorf("offline requests: %v", f.requests)
			}
		})
	}
}

func TestAllRelationsCustomCycleSharedTargetAndContextLeaf(t *testing.T) {
	f := newAPIFixture(t)
	testutil.WriteManifest(t, f.views, "graphs/anything.yaml", "Resource", "item.example.v1", `resource: {apiVersion: example.test/v1, kind: Item}
relations:
  - {id: links, via: nameRef, path: '.spec.links[*]', to: {apiVersion: example.test/v1, kind: Item}}
  - {id: mentions, via: nameRef, path: '.spec.mentions[*]', explicitOnly: true, to: {apiVersion: example.test/v1, kind: Item}}`)
	const docs = `apiVersion: example.test/v1
kind: ItemList
items:
  - {metadata: {name: a}, spec: {links: [b,c], mentions: [note]}}
  - {metadata: {name: b}, spec: {links: [d]}}
  - {metadata: {name: c}, spec: {links: [d]}}
  - {metadata: {name: d}, spec: {links: [a]}}
  - {metadata: {name: note}, spec: {links: [unrelated]}}
  - {metadata: {name: unrelated}}
`
	args := []string{"item/a", "--offline", "-f", "-", "--all-relations", "--view", "name"}
	out := f.success(docs, args...)
	testutil.CheckRows(t, out, `NAMESPACE NAME
default Item/a
├── Item/b
│ └── Item/d
├── Item/c
│ └── Item/d
└── Item/note`)
	if again := f.success(docs, args...); again != out {
		t.Fatalf("unstable overview:\n%s\n%s", out, again)
	}
}

func TestAllRelationsScopesSharedGatewayToEachRoute(t *testing.T) {
	const file = "testdata/route-branches.yaml"
	for _, offline := range []bool{false, true} {
		f := newRelationFixture(t, file, "gateway.networking.k8s.io")
		args := []string{"httproute/shop", "-n", "demo", "--all-relations", "--view", "name"}
		if offline {
			args = append(args, "--offline", "-f", file)
		}
		out := f.success("", args...)
		branches := make(map[string]string)
		var route string
		for _, line := range strings.Split(out, "\n") {
			if _, name, found := strings.Cut(line, "HTTPRoute/"); found {
				route = strings.TrimSpace(name)
			}
			branches[route] += line + "\n"
		}
		for _, tc := range []struct{ name, secret string }{{"shop", "shop-tls"}, {"plain", ""}, {"admin", "admin-tls"}} {
			part := branches[tc.name]
			wantCount := 0
			if tc.secret != "" {
				wantCount = 1
			}
			if !strings.Contains(part, "Gateway/public") || strings.Count(part, "Secret/") != wantCount ||
				tc.secret != "" && !strings.Contains(part, "Secret/"+tc.secret) {
				t.Errorf("route %s: %s", tc.name, out)
			}
		}
		if !strings.Contains(branches["plain"], "Service/web") || !strings.Contains(out, "Env/PORT") {
			t.Fatal(out)
		}
	}
}

func TestAllRelationsOfflinePartialInputAndFlags(t *testing.T) {
	f := newAPIFixture(t)
	const doc = `apiVersion: v1
kind: Pod
metadata: {name: lone}
spec: {containers: [{name: main, envFrom: [{secretRef: {name: absent}}], env: [{name: MODE, value: local}]}]}
`
	out := f.success(doc, "--all-relations", "--offline", "-f", "-", "--view", "env/value")
	testutil.CheckRows(t, out, "NAMESPACE NAME VALUE\ndefault Pod/lone\n└── Container/main\n└── Env/MODE local")
	for _, flags := range [][]string{
		{"--all-relations", "--relations", "secrets"}, {"--all-relations", "--query", "pods"},
		{"--all-relations", "-w"}, {"--all-relations", "--max-depth=-1"}, {"--max-depth=1"}, {"--max-depth=0"},
	} {
		code, stdout, diagnostic := f.run("", append([]string{"pod"}, flags...)...)
		if code == 0 || stdout != "" || !strings.Contains(diagnostic, "all-relations") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", flags, code, stdout, diagnostic)
		}
	}
	if len(f.requests) != 0 {
		t.Fatalf("unexpected requests: %v", f.requests)
	}
}

func TestAllRelationsValidatesViewsBeforeFetchingObjects(t *testing.T) {
	const file = "testdata/virtual.yaml"
	f := newRelationFixture(t, file, "apps")
	for _, selection := range [][]string{{"--view", "invented"}, {"--column", "container/image", "--max-depth=1"}} {
		args := append([]string{"deploy/web", "--all-relations"}, selection...)
		code, out, diagnostic := f.run("", args...)
		if code == 0 || out != "" || !strings.Contains(diagnostic, "unknown") || f.requested("/namespaces/") {
			t.Fatalf("%v: %d %q %q, requests %v", args, code, out, diagnostic, f.requests)
		}
	}
	const lone = "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: lone, namespace: demo}\n"
	out := f.success(lone, "deploy/lone", "--all-relations", "--offline", "-f", file, "-f", "-", "--column", "container/image")
	testutil.CheckRows(t, out, "NAMESPACE NAME\ndemo Deployment/lone")
}
