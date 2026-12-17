package show

import (
	"context"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestRowProjectionValidatesSources(t *testing.T) {
	const group = "rows:\n  - under: container\n    label: Entry\n    sources:\n      - "
	for _, tc := range []struct{ name, source, diagnostic string }{
		{"unbound-scope", "{from: missing, name: .name, value: [{path: .value}]}", "unknown scope"},
		{"unknown-relation", "{from: variable, name: .name, value: [{relation: absent, targetPath: .data}]}", "unknown relation"},
		{"unrelated-collection", "{from: import, name: .name, value: [{relation: env-secret, targetPath: .data}]}", "scope"},
		{"keyed-import", "{from: variable, entries: [{relation: env-secret, targetPath: .data}]}", "individual key"},
		{"unknown-decoder", "{from: variable, name: .name, value: [{relation: env-secret, targetPath: .data, decode: shell}]}", "unknown decoder"},
		{"ambiguous-value", "{from: variable, name: .name, value: [{path: .value, literal: x}]}", "choose one"},
		{"import-with-name", "{from: import, name: .name, entries: [{relation: import-configmap, targetPath: .data}]}", "own names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.WriteView(t, dir, "resource/pod/check.yaml", "v1", "Pod", "check", group+tc.source)
			c, err := testCatalog(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.table([]string{"pod"}, []string{"check"})
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Errorf("validation error = %v, want %s", err, tc.diagnostic)
			}
		})
	}
}

func TestRootProjectionUsesTypedRelation(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/certificate.cert-manager.io/authority.yaml", "cert-manager.io/v1", "Certificate", "authority", `
rows:
  - label: Authority
    sources:
      - name: .metadata.name
        value: [{relation: issuer, targetPath: .spec.serial}]`)
	c, err := testCatalog(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"certificate.cert-manager.io"}, []string{"authority"})
	if err != nil {
		t.Fatal(err)
	}
	objects := envFixture{
		"Issuer/local":        jsonViewObject(t, `{"apiVersion":"cert-manager.io/v1","kind":"Issuer","spec":{"serial":8}}`),
		"ClusterIssuer/local": jsonViewObject(t, `{"apiVersion":"cert-manager.io/v1","kind":"ClusterIssuer","spec":{"serial":23}}`),
	}
	for _, tc := range []struct{ kind, wantSource, wantValue string }{
		{"", "Issuer/local", "8"}, {"ClusterIssuer", "ClusterIssuer/local", "23"},
	} {
		crt := jsonViewObject(t, `{"apiVersion":"cert-manager.io/v1","kind":"Certificate","metadata":{"name":"demo-cert","namespace":"demo"},"spec":{"issuerRef":{"name":"local","kind":"`+tc.kind+`"}}}`)
		node, err := v.renderNode(context.Background(), crt, "", objects)
		if err != nil {
			t.Fatal(err)
		}
		rows := plainTreeRows(node)
		if len(rows) != 2 || !strings.Contains(rows[1][nameColumn], "Authority demo-cert") || rows[1][4] != tc.wantSource || rows[1][5] != tc.wantValue {
			t.Errorf("kind %q: got rows %v", tc.kind, rows)
		}
	}
	v.render, err = parseRender("Certificate", "{{.Resource.spec.private}}", nil)
	if err != nil {
		t.Fatal(err)
	}
	crt := jsonViewObject(t, `{"apiVersion":"cert-manager.io/v1","kind":"Certificate","metadata":{"name":"demo-cert","namespace":"demo"},"spec":{"issuerRef":{"name":"missing"},"private":"unpublished-display-marker"}}`)
	_, err = v.renderNode(context.Background(), crt, "", objects)
	if err == nil || !strings.Contains(err.Error(), "demo-cert") || strings.Contains(err.Error(), "unpublished-display-marker") {
		t.Fatalf("expected an object identity without its rendered value: %v", err)
	}
}

func TestMetadataOnlyRootProjection(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/tag.yaml", "*", "*", "tag", `
rows:
  - label: Tag
    sources:
      - name: .metadata.name
        value: [{path: .metadata.labels.tag, source: label, default: ""}]`)
	c, err := testCatalog(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"secret"}, []string{"tag"})
	if err != nil {
		t.Fatal(err)
	}
	if v.needsObject() {
		t.Fatal("a metadata-only row projection requested a full object")
	}
}
