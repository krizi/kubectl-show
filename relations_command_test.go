package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestRelationsCommandOffline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	list := func(args ...string) string {
		t.Helper()
		code, out, diagnostic := runCLI("", append([]string{"relations"}, args...)...)
		if code != 0 || diagnostic != "" {
			t.Fatalf("relations %v: %d %s", args, code, diagnostic)
		}
		return out
	}
	for _, tc := range []struct {
		source    string
		neighbors []string
	}{
		{"deploy", []string{"deployments -> replicasets", "deployments -> namespaces"}},
		{"po", []string{"pods -> configmaps", "pods -> secrets", "pods <- replicasets", "pods <- statefulsets", "pods <- services"}},
	} {
		out := list(tc.source)
		for _, neighbor := range tc.neighbors {
			if !strings.Contains(out, neighbor) {
				t.Errorf("missing direct step %q in %s", neighbor, out)
			}
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.Count(line, " -> ")+strings.Count(line, " <- ") > 1 {
				t.Fatalf("listed an indirect neighbor: %s", line)
			}
		}
	}
	if list("pod/web") != list("pods") {
		t.Fatal("named Pod and plural should have the same neighbors")
	}
	for _, tc := range []struct{ from, to, path string }{
		{"deploy", "pods", "deployments -> replicasets -> pods"},
		{"po", "deploy", "pods <- replicasets <- deployments"},
	} {
		if got := strings.TrimSpace(list(tc.from, tc.to)); got != tc.path {
			t.Fatalf("path %q -> %q = %q, want %q", tc.from, tc.to, got, tc.path)
		}
	}
	testutil.CheckRows(t, list("deploy", "pods", "--show-views"), `deployments -> replicasets -> pods

RESOURCE LAYOUTS
deployments
replicasets
pods`)
	testutil.CheckRows(t, list("--show-views", "cert", "po"), `Certificate.v1.cert-manager.io -> secrets <- pods

RESOURCE LAYOUTS
Certificate.v1.cert-manager.io
secrets
pods`)
	all := list()
	if strings.Count(all, "pods -> secrets") != 1 || strings.Contains(all, " <- ") || all != list() {
		t.Fatalf("overview should list each declared direction once in stable order:\n%s", all)
	}
	cert := strings.ToLower(list("cert"))
	for _, target := range []string{"secret", "clusterissuer", "-> issuer"} {
		if !strings.Contains(cert, target) {
			t.Fatalf("missing certificate target %q in\n%s", target, cert)
		}
	}
	mixed := strings.ToLower(strings.TrimSpace(list("po", "cert")))
	if !strings.HasPrefix(mixed, "pods -> secrets <- certificate") {
		t.Fatalf("mixed path = %q", mixed)
	}
	code, help, _ := runCLI("", "help", "relations")
	if code != 0 || !strings.Contains(help, "kubectl orm relations") || !strings.Contains(help, "--show-views") {
		t.Fatalf("relations help: %s", help)
	}
	for _, args := range [][]string{{"--show-views"}, {"deploy", "--show-views"}} {
		code, out, diagnostic := runCLI("", append([]string{"relations"}, args...)...)
		if code == 0 || out != "" || !strings.Contains(diagnostic, "--show-layouts") || !strings.Contains(diagnostic, "TARGET") {
			t.Errorf("relations %v: code=%d stdout=%q stderr=%q", args, code, out, diagnostic)
		}
	}
}

func TestRelationPathViewsUseExactCatalogKinds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	testutil.WriteManifest(t, dir, "resource/tenant/resource.yaml", "Resource", "tenant", `resource: {apiVersion: tenant.example/v1, kind: Pod}
relations:
  - {id: state, via: nameRef, path: .spec.state, to: {apiVersion: apps/v1, kind: ReplicaSet}}
`)
	const column = "columns: [{header: LABEL, path: .metadata.name}]"
	testutil.WriteView(t, dir, "resource/owner.yaml", "*", "*", "owner", column)
	testutil.WriteView(t, dir, "resource/tenant/tenant-view.yaml", "tenant.example/v1", "Pod", "tenant-view", column)
	testutil.WriteView(t, dir, "resource/replicasets.apps/revision.yaml", "apps/v1", "ReplicaSet", "revision", column)
	testutil.WriteView(t, dir, "resource/replicaset/overview.yaml", "apps/v1", "ReplicaSet", "overview", column)
	code, out, diagnostic := runCLI("", "relations", "Pod.v1.tenant.example", "rs", "--show-views")
	if code != 0 || diagnostic != "" {
		t.Fatalf("relations with local views: %d %s", code, diagnostic)
	}
	testutil.CheckRows(t, out, `Pod.v1.tenant.example -> replicasets

RESOURCE LAYOUTS
Pod.v1.tenant.example owner, tenant-view
replicasets overview, owner, revision`)
}

func TestRelationsCommandUsesLocalDefinitions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	testutil.WriteManifest(t, dir, "resource/jobsboard/resource.yaml", "Resource", "jobsboard", `resource: {apiVersion: work.example/v1, kind: Board}
relations:
  - {id: owner, via: nameRef, path: .spec.team, to: {apiVersion: work.example/v1, kind: Team}}
`)
	testutil.WriteManifest(t, dir, "resource/isolated/resource.yaml", "Resource", "isolated", "resource: {apiVersion: work.example/v1, kind: Island}\n")
	for _, name := range []string{"board", "Board.work.example", "boards.v1.work.example", "Team.work.example"} {
		code, out, diagnostic := runCLI("", "relations", name)
		if code != 0 || !slices.Contains(strings.Fields(out), "owner") {
			t.Fatalf("relations %q: %s %s", name, out, diagnostic)
		}
	}
	code, out, diagnostic := runCLI("", "relations", "island")
	if code != 0 || !strings.Contains(strings.ToLower(out), "no") || diagnostic != "" {
		t.Fatalf("isolated kind: %d %s %s", code, out, diagnostic)
	}
	for _, args := range [][]string{{"jobsboard"}, {"isolated"}, {"island", "cm"}, {"island", "cm", "--show-views"}, {"po", "deploy", "rs"}} {
		if code, out, diagnostic := runCLI("", append([]string{"relations"}, args...)...); code == 0 || out != "" || diagnostic == "" {
			t.Fatalf("invalid relations arguments %v: %d %q %q", args, code, out, diagnostic)
		}
	}
}

func TestRelationsCommandExplainsAmbiguousPathsAndKinds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", testutil.WriteFile(t, t.TempDir(), "broken-kubeconfig", "{"))
	for kind, targets := range map[string][]string{"Start": {"Left", "Right"}, "Left": {"End"}, "Right": {"End"}} {
		def := "resource: {apiVersion: test.io/v1, kind: " + kind + "}\nrelations:\n"
		for _, target := range targets {
			def += "  - {id: " + strings.ToLower(target) + ", via: nameRef, path: .spec.ref, to: {apiVersion: test.io/v1, kind: " + target + "}}\n"
		}
		testutil.WriteManifest(t, dir, "resource/"+strings.ToLower(kind)+"/resource.yaml", "Resource", strings.ToLower(kind), def)
	}
	testutil.WriteManifest(t, dir, "resource/left-v2/resource.yaml", "Resource", "left-v2", "resource: {apiVersion: test.io/v2, kind: Left}\n")
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"start", "end"}, []string{"ambiguous relation path",
			"Start.v1.test.io -> Left.v1.test.io -> End.v1.test.io",
			"Start.v1.test.io -> Right.v1.test.io -> End.v1.test.io"}},
		{[]string{"left"}, []string{"ambiguous resource", "Left.v1.test.io", "Left.v2.test.io"}},
	}
	for _, tc := range cases {
		code, out, diagnostic := runCLI("", append([]string{"relations"}, tc.args...)...)
		if code == 0 || out != "" {
			t.Fatalf("relations %v: code=%d output=%q", tc.args, code, out)
		}
		for _, fragment := range tc.want {
			if !strings.Contains(diagnostic, fragment) {
				t.Errorf("relations %v: missing %q in %q", tc.args, fragment, diagnostic)
			}
		}
	}
	code, path, diagnostic := runCLI("", "relations", "Left.v1.test.io", "end")
	if code != 0 || strings.TrimSpace(path) != "Left.v1.test.io -> End.v1.test.io" || diagnostic != "" {
		t.Fatalf("qualified kind: %d %q %q", code, path, diagnostic)
	}
	const start = "apiVersion: test.io/v1\nkind: Start\nmetadata: {name: one}\n"
	code, out, diagnostic := runCLI(start, "start", "--offline", "-f", "-", "--relations", "end")
	if code == 0 || out != "" || !strings.Contains(diagnostic, "Left") || !strings.Contains(diagnostic, "Right") || !strings.Contains(diagnostic, "--query") {
		t.Fatalf("ambiguous --relations: %d %q %q", code, out, diagnostic)
	}
}

func TestRelationsCommandPathsRunAsQueries(t *testing.T) {
	t.Run("choose views from the displayed path", func(t *testing.T) {
		f := newRelationAPI(t)
		description := f.success("", "relations", "deploy", "po", "--show-views")
		path, _, _ := strings.Cut(description, "\n")
		out := f.success("", "deployment/app", "--query", path, "--view", "deployments/status,replicasets/name,pods/resources")
		for _, fragment := range []string{"REPLICAS", "CPU-REQ", "Deployment/app", "ReplicaSet/app-v2", "Pod/app-xyz"} {
			if !strings.Contains(out, fragment) {
				t.Errorf("missing %s in selected views:\n%s", fragment, out)
			}
		}
	})
	for _, tc := range []struct {
		from, to, anchor string
		want             []string
	}{
		{"deploy", "pods", "deployment/app", []string{"Deployment/app", "ReplicaSet/app-v2", "Pod/app-xyz"}},
		{"po", "cert", "pod/db-0", []string{"Pod/db-0", "Secret/db-tls", "Certificate/db-cert"}},
	} {
		t.Run(tc.from+" to "+tc.to, func(t *testing.T) {
			f := newRelationAPI(t)
			path := strings.TrimSpace(f.success("", "relations", tc.from, tc.to))
			out := f.success("", tc.anchor, "--query", path)
			for _, kind := range tc.want {
				if !strings.Contains(out, kind) {
					t.Errorf("copied query %q is missing %s:\n%s", path, kind, out)
				}
			}
		})
	}
	t.Run("custom kind with irregular plural", func(t *testing.T) {
		f := newScopedRelationAPI(t, ".spec.entries")
		path := strings.TrimSpace(f.success("", "relations", "widget", "colorbook"))
		out := f.success("", "widget/one", "--query", path)
		for _, kind := range []string{"Widget/one", "ColorBook/shared"} {
			if !strings.Contains(out, kind) {
				t.Errorf("copied query %q is missing %s:\n%s", path, kind, out)
			}
		}
	})
}
