package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMExternalSecretMergeKeys(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const target = "apiVersion: v1\nkind: Secret\nmetadata: {name: target}\nstringData: {original: from-git}\n"
	const fixture = "provides:\n- apiVersion: v1\n  kind: Secret\n  metadata: {name: target}\n"
	external := func(name, mode, data string) string {
		return fmt.Sprintf("apiVersion: external-secrets.io/v1\nkind: ExternalSecret\nmetadata: {name: %s}\nspec: {target: {name: target, creationPolicy: %s}, %s}\n", name, mode, data)
	}
	const data = "data: [{secretKey: added, remoteRef: {key: db}}]"
	const secondKey = "data: [{secretKey: original, remoteRef: {key: old}}]"
	var cases = []struct {
		name, input, policy, consumerKey, status string
		code                                     int
	}{
		{"merge-absent", external("sync", "Merge", data), "", "added", "MISSING", 1},
		{"merge-declared", target + "---\n" + external("sync", "Merge", data), "", "added", "OK", 0},
		{"merge-keeps-original", target + "---\n" + external("sync", "Merge", data), "", "original", "OK", 0},
		{"merge-closed", target + "---\n" + external("sync", "Merge", data), "", "absent", "MISSING KEY", 1},
		{"merge-open", target + "---\n" + external("sync", "Merge", "dataFrom: [{extract: {key: bulk}}]"), "", "absent", "UNCHECKED", 2},
		{"merge-open-keeps-original", target + "---\n" + external("sync", "Merge", "dataFrom: [{extract: {key: bulk}}]"), "", "original", "OK", 0},
		{"merge-provided", external("sync", "Merge", data), fixture + "  keys: [original]\n", "added", "OK", 0},
		{"merge-provided-keeps-original", external("sync", "Merge", data), fixture + "  keys: [original]\n", "original", "OK", 0},
		{"merge-provided-closed", external("sync", "Merge", data), fixture + "  keys: [original]\n", "absent", "MISSING KEY", 1},
		{"merge-provided-open", external("sync", "Merge", data), fixture, "absent", "UNCHECKED", 2},
		{"create-or-merge-absent", external("sync", "CreateOrMerge", data), "", "added", "OK", 0},
		{"create-or-merge-existing", target + "---\n" + external("sync", "CreateOrMerge", data), "", "added", "OK", 0},
		{"create-or-merge-keeps-original", target + "---\n" + external("sync", "CreateOrMerge", data), "", "original", "OK", 0},
		{"immutable-input", target + "immutable: true\n---\n" + external("sync", "Merge", data), "", "added", "MISSING KEY", 1},
		{"immutable-existing", target + "---\n" + external("sync", "CreateOrMerge, immutable: true", data), "", "added", "MISSING KEY", 1},
		{"immutable-created", external("sync", "CreateOrMerge, immutable: true", data), "", "added", "OK", 0},
		{"immutable-provided", external("sync", "CreateOrMerge, immutable: true", data), fixture + "  keys: [original]\n", "added", "MISSING KEY", 1},
		{"immutable-owned-target", external("z", "Owner, immutable: true", secondKey) + "---\n" + external("a", "Merge", data), "", "added", "MISSING KEY", 1},
		{"none-keeps-original", target + "---\n" + external("sync", "None", data), "", "added", "MISSING KEY", 1},
		{"merge-before-owner", external("a", "Merge", data) + "---\n" + external("z", "Owner", secondKey), "", "added", "OK", 0},
		{"merge-after-owner", external("a", "Owner", secondKey) + "---\n" + external("z", "Merge", data), "", "added", "OK", 0},
		{"create-or-merge-before-owner", external("a", "CreateOrMerge", data) + "---\n" + external("z", "Owner", secondKey), "", "added", "OK", 0},
		{"two-creating-merges", external("a", "CreateOrMerge", secondKey) + "---\n" + external("z", "CreateOrMerge", data), "", "added", "OK", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.input + "---\n" + fmt.Sprintf("apiVersion: v1\nkind: Pod\nmetadata: {name: consumer}\nspec: {containers: [{name: app, env: [{name: K, valueFrom: {secretKeyRef: {name: target, key: %s}}}]}]}\n", tc.consumerKey)
			args := []string{"--offline", "-f", "-"}
			if tc.policy != "" {
				args = append(args, "--policy", testutil.WriteFile(t, t.TempDir(), "policy.yaml", tc.policy))
			}
			code, out, diag := runCLI(in, append([]string{"check"}, args...)...)
			if code != tc.code || !strings.Contains(out, tc.status+" STDIN Pod/default/consumer") {
				t.Fatalf("check exit %d: %s%s", code, out, diag)
			}
			if tc.name == "merge-declared" || tc.name == "merge-provided" {
				code, out, diag = runCLI(in, append([]string{"query", "SELECT status, origin FROM views.secret-refs WHERE source='consumer'"}, args...)...)
				if code != 0 || !strings.Contains(out, "OK") || tc.policy == "" && !strings.Contains(out, "manifest") || tc.policy != "" && !strings.Contains(out, "provided by") {
					t.Fatalf("view exit %d: %s%s", code, out, diag)
				}
			}
		})
	}
}

func TestORMTransitiveProducersAndCycles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	const seed = "apiVersion: test.example/v1\nkind: NoticeIssuer\nmetadata: {name: app}\n"
	mapRule := func(source, api, target, name string) {
		testutil.WriteManifest(t, dir, source+"/resource.yaml", "Resource", strings.ToLower(source), fmt.Sprintf(`entity:
  name: %s
  source: {apiVersion: test.example/v1, kind: %s}
  associations:
    - name: output
      many-to-one: {apiVersion: %s, kind: %s}
      join: {via: nameRef, nameTemplate: '%s'}
      produces: {keys: password}`, source, source, api, target, name))
	}
	mapRule("NoticeIssuer", "test.example/v1", "KeyBundle", "{{.Resource.metadata.name}}")
	mapRule("KeyBundle", "v1", "Secret", "{{.Resource.metadata.name}}-secret")
	const pod = "apiVersion: v1\nkind: Pod\nmetadata: {name: client}\nspec: {containers: [{name: c, env: [{name: DB, valueFrom: {secretKeyRef: {name: app-secret, key: password}}}]}]}\n"
	for _, input := range []string{seed + "---\n" + pod, pod + "---\n" + seed} {
		code, out, err := runCLI(input, "check", "--offline", "-f", "-")
		if code != 0 || !strings.Contains(out, "derived from KeyBundle/default/app (output)") || !strings.Contains(out, "0 broken") {
			t.Fatalf("transitive check %d: %s%s", code, out, err)
		}
		code, out, err = runCLI(input, "query", "SELECT s.name FROM Secret s", "--offline", "-f", "-")
		if code != 0 || !strings.Contains(out, "app-secret") {
			t.Fatalf("transitive query %d: %s%s", code, out, err)
		}
	}
	if code, out, diag := runCLI(pod, "check", "--offline", "-f", "-"); code != 1 || !strings.Contains(out, "MISSING") {
		t.Fatalf("unprovided dependency %d: %s%s", code, out, diag)
	}
	mapRule("KeyBundle", "test.example/v1", "NoticeIssuer", "{{.Resource.metadata.name}}")
	if code, out, diag := runCLI(seed, "check", "--offline", "-f", "-"); code != 0 || !strings.Contains(out, "0 broken") {
		t.Fatalf("cycle to existing identity %d: %s%s", code, out, diag)
	}
	mapRule("KeyBundle", "test.example/v1", "NoticeIssuer", `{{if ne .Resource.metadata.name "appxx"}}{{.Resource.metadata.name}}x{{end}}`)
	if code, out, diag := runCLI(seed, "check", "--offline", "-f", "-"); code != 0 || !strings.Contains(out, "KeyBundle/default/appxx") {
		t.Fatalf("terminating recursive producer %d: %s%s", code, out, diag)
	}
	mapRule("KeyBundle", "test.example/v1", "NoticeIssuer", "{{.Resource.metadata.name}}x")
	if code, out, diag := runCLI(seed, "check", "--offline", "-f", "-"); code == 0 || !strings.Contains(diag, "producer cycle") {
		t.Fatalf("cycle producing fresh identities %d: %s%s", code, out, diag)
	}
}

func TestORMStandaloneMergeProducer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	catalog := testutil.WriteManifest(t, dir, "writer/resource.yaml", "Resource", "contributor", `entity:
  name: ConfigContributor
  source: {apiVersion: test.example/v1, kind: ConfigContributor}
  associations:
    - name: config
      many-to-one: {entity: ConfigMap}
      join: {via: nameRef, path: .metadata.name}
      produces: {keys: rendered, mergeWhen: 'true'}`)
	if code, out, diag := runCLI("", "config", "validate", catalog, "-o", "yaml"); code != 0 || !strings.Contains(out, "mergeWhen:") {
		t.Fatalf("export additive producer %d: %s%s", code, out, diag)
	}
	const input = "apiVersion: test.example/v1\nkind: ConfigContributor\nmetadata: {name: cfg}\n---\napiVersion: v1\nkind: Pod\nmetadata: {name: client}\nspec: {containers: [{name: c, env: [{name: CFG, valueFrom: {configMapKeyRef: {name: cfg, key: rendered}}}]}]}\n"
	if code, out, diag := runCLI(input, "check", "--offline", "-f", "-"); code != 1 || !strings.Contains(out, "MISSING") {
		t.Fatalf("missing target %d: %s%s", code, out, diag)
	}
	for _, immutable := range []bool{false, true} {
		manifest := fmt.Sprintf("---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: cfg}\nimmutable: %t\n", immutable)
		code, out, diag := runCLI(input+manifest, "check", "--offline", "-f", "-")
		if immutable && (code != 1 || !strings.Contains(out, "MISSING KEY")) || !immutable && code != 0 {
			t.Fatalf("existing target immutable=%v exit %d: %s%s", immutable, code, out, diag)
		}
	}
}

func TestORMClusterProducerNeedsTargetNamespace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "ns/resource.yaml", "Resource", "ns-config", `entity:
  name: Namespace
  source: {apiVersion: v1, kind: Namespace}
  associations:
    - name: config
      many-to-one: {entity: ConfigMap}
      join: {via: nameRef, path: .metadata.name}
      produces: {}`)
	const input = "apiVersion: v1\nkind: Namespace\nmetadata: {name: demo}\n"
	code, out, diag := runCLI(input, "check", "--offline", "-f", "-")
	if code != 2 || !strings.Contains(diag, "namespaced ConfigMap target requires a valid namespace") {
		t.Fatalf("producer with unresolvable scope %d: %s%s", code, out, diag)
	}
}
