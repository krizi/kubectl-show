package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMEntityMapping(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	testutil.WriteManifest(t, dir, "a-ticket.yaml", "Resource", "ticket", `entity:
  name: WorkOrder
  source: {apiVersion: example.org/v1, kind: Ticket}
  id: [serial]
  properties:
    serial: {type: integer, path: .spec.number, required: true}
    accountNumber: {type: integer, path: .spec.customer}
    batches: {type: list, path: .spec.batches, items: {type: list, items: {type: integer}}}
    attributes: {type: map, path: .spec.tags, values: {type: string}}
    delivery:
      type: component
      path: .spec.shipping
      properties:
        town: {type: string, path: .city}
        lines: {type: list, path: .items, items: {type: component, properties: {units: {type: integer, path: .qty}}}}
  associations:
    - name: account
      many-to-one: {entity: BillingAccount}
      inverse: orders
      join: {via: propertyRef, property: accountNumber}`)
	testutil.WriteManifest(t, dir, "z-account.yaml", "Resource", "account", `entity:
  name: BillingAccount
  source: {apiVersion: example.org/v1, kind: Account}
  id: [number]
  properties:
    number: {type: integer, path: .spec.number}`)
	base := `apiVersion: example.org/v1
kind: Ticket
metadata: {name: one}
spec:
  number: 9
  customer: 41
  batches: [[11,12],[21]]
  tags: {team: ops}
  shipping: {city: Bern, items: [{qty: 4}, {qty: 11}]}
---
apiVersion: example.org/v1
kind: Ticket
metadata: {name: two}
spec: {number: 0}
---
apiVersion: example.org/v1
kind: Account
metadata: {name: primary}
spec: {number: 41}
`
	for _, tc := range []struct{ q, want string }{
		{"SELECT w.id,w.delivery.town,a.name FROM WorkOrder w JOIN w.account a", "id town name 9 Bern primary"},
		{"SELECT a.id,w.id FROM BillingAccount a INNER JOIN a.orders w", "id id 41 9"},
		{"SELECT w.id,sum(i.units) AS total FROM WorkOrder w LEFT JOIN w.delivery.lines i GROUP BY w.id ORDER BY w.id", "id total 0 <none> 9 15"},
		{"SELECT i.units FROM WorkOrder w JOIN w.delivery.lines i ORDER BY i.units", "units 4 11"},
		{"SELECT x.key,x.value FROM WorkOrder w JOIN w.attributes x", "key value team ops"},
		{"SELECT n.value FROM WorkOrder w JOIN w.batches b JOIN b.value n ORDER BY n.value", "value 11 12 21"},
		{"SELECT w.id FROM WorkOrder w JOIN BillingAccount a ON w.accountNumber=a.id", "id 9"},
	} {
		code, out, diag := runCLI(base, "query", tc.q, "--flat", "--offline", "-f", "-")
		if code != 0 || strings.Join(strings.Fields(out), " ") != tc.want {
			t.Fatalf("%s: %d %s%s", tc.q, code, out, diag)
		}
	}
	for _, tc := range []struct {
		old, repl, want string
		code            int
	}{
		{"", "", "Account/default/primary", 0},
		{"customer: 41", "customer: 999", "MISSING", 1},
		{"number: 0", "number: 9", "duplicate entity id", 1},
		{"number: 0", "unused: 0", "required property WorkOrder.serial", 1},
		{"qty: 11", "qty: many", "expects integer", 1},
	} {
		in := base
		if tc.old != "" {
			in = strings.Replace(in, tc.old, tc.repl, 1)
		}
		code, out, diag := runCLI(in, "check", "--offline", "-f", "-")
		if code != tc.code || !strings.Contains(out, tc.want) {
			t.Fatalf("%d %s%s", code, out, diag)
		}
	}
}

func TestORMEntityOverlayRebindsInheritedJoin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "pod.yaml", "Resource", "pod-override", `entity:
  name: Pod
  source: {apiVersion: v1, kind: Pod}
  properties:
    nodeName: {type: string, path: .spec.placement}
    phase: {type: string, path: .status.stage}`)
	in := `apiVersion: v1
kind: Pod
metadata: {name: frontend}
spec: {placement: worker}
status: {stage: Starting}
---
apiVersion: v1
kind: Node
metadata: {name: worker}
`
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"query", "SELECT p.phase,n.name FROM Pod p JOIN p.node n"}, "Node/worker worker └── Pod/default/frontend Starting"},
		{[]string{"view", "pod-placement"}, "Pod/default/frontend Starting ├── node │ └── Node/worker └── candidateNodes └── Node/worker"},
		{[]string{"check"}, "Node/worker .spec.placement"},
	} {
		code, out, diag := runCLI(in, append(tc.args, "-f", "-")...)
		if code != 0 || !strings.Contains(strings.Join(strings.Fields(out), " "), tc.want) {
			t.Fatalf("%v: %d %s%s", tc.args, code, out, diag)
		}
	}
}

func TestORMEntityMappingsRejectInvalidDefinitions(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{"id: [unknown]", "scalar property"},
		{"properties: {n: {type: counter}}", "unknown property type"},
		{"properties: {n: {type: integer, items: {type: string}}}", "items"},
		{"associations: [{name: test, one-to-one: {entity: Missing}, join: {via: nameRef, path: .spec.x}}]", "unknown target entity"},
		{"associations: [{name: test, many-to-one: {entity: Pod}, one-to-one: {entity: Pod}, join: {via: nameRef, path: .spec.x}}]", "exactly one"},
		{"associations: [{name: test, many-to-one: {entity: Pod}, join: {via: propertyRef, property: name, referencedProperty: labels}}]", "scalar property"},
	} {
		dir := t.TempDir()
		t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
		testutil.WriteManifest(t, dir, "custom.yaml", "Resource", "test", "entity:\n  name: TestEntity\n  source: {apiVersion: test.io/v1, kind: Test}\n  "+tc.fields)
		if code, _, diag := runCLI("", "config", "validate"); code == 0 || !strings.Contains(diag, tc.want) {
			t.Fatalf("%s: %d %s", tc.fields, code, diag)
		}
	}
}

func TestORMEmbeddedEntityConstraint(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	in := `apiVersion: apps/v1
kind: Deployment
metadata: {name: frontend}
spec: {template: {spec: {containers: [{name: server, image: 42}]}}}`
	code, out, diag := runCLI(in, "check", "-f", "-")
	if code != 1 || !strings.Contains(out, "Container.image expects string") {
		t.Fatalf("check: %d %s%s", code, out, diag)
	}
}

func TestORMCompatibleVersionsAndScopedKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	testutil.WriteManifest(t, dir, "ledger.yaml", "Resource", "ledger", `entity:
  name: Ledger
  source: {apiVersion: acct.example/v1, kind: Account}
  versions: [v1beta1]
  id: [code]
  properties: {code: {type: string, path: .spec.code}}`)
	testutil.WriteManifest(t, dir, "claim.yaml", "Resource", "claim", `entity:
  name: Claim
  source: {apiVersion: acct.example/v1, kind: Claim}
  versions: [v1beta1]
  properties: {ledger: {type: string, path: .spec.account}}
  associations:
    - name: account
      one-to-one: {entity: Ledger}
      inverse: claim
      join: {via: propertyRef, property: ledger}`)
	const in = `apiVersion: v1
kind: List
items:
- {apiVersion: acct.example/v1, kind: Account, metadata: {name: one}, spec: {code: a}}
- {apiVersion: acct.example/v1beta1, kind: Account, metadata: {name: two}, spec: {code: b}}
- {apiVersion: acct.example/v1, kind: Claim, metadata: {name: first}, spec: {account: b}}
- {apiVersion: acct.example/v1beta1, kind: Claim, metadata: {name: last}, spec: {account: a}}
`
	for _, tc := range []struct{ q, want string }{
		{"SELECT l.name FROM Ledger l ORDER BY l.name", "name one two"},
		{`SELECT l.name FROM "acct.example/v1/Account" l`, "name one"},
		{"SELECT l.name,c.name FROM Ledger l JOIN l.claim c ORDER BY l.name", "name name one last two first"},
		{`SELECT c.name,l.name FROM Claim c JOIN "acct.example/v1beta1/Account" l VIA c.account`, "name name first two"},
	} {
		code, out, diag := runCLI(in, "query", tc.q, "-f", "-")
		if code != 0 || strings.Join(strings.Fields(out), " ") != tc.want {
			t.Fatalf("%s: %d %s%s", tc.q, code, out, diag)
		}
	}
	if code, out, diag := runCLI(in, "check", "-f", "-"); code != 0 {
		t.Fatalf("mixed versions: %d %s%s", code, out, diag)
	}
	if code, out, diag := runCLI(strings.Replace(in, "account: a", "account: b", 1), "check", "-f", "-"); code != 1 || !strings.Contains(out, "one-to-one") {
		t.Fatalf("cardinality: %d %s%s", code, out, diag)
	}
}

func TestORMVirtualAssociationInCheckAndView(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "container.yaml", "Resource", "container-check", `entity:
  name: Container
  source: {apiVersion: virtual/v1, kind: Container}
  associations:
    - name: imageCredential
      many-to-one: {entity: Secret}
      join: {via: propertyRef, property: image, referencedProperty: name}`)
	const pod = `apiVersion: apps/v1
kind: Deployment
metadata: {name: one}
spec: {template: {spec: {containers: [{name: c, image: absent}]}}}`
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"check"}, 1}, {[]string{"view", "secret-refs", "--flat"}, 0},
	} {
		code, out, diag := runCLI(pod, append(tc.args, "-f", "-")...)
		if code != tc.code || !strings.Contains(out, "MISSING") || !strings.Contains(out, "imageCredential") {
			t.Fatalf("%v: %d %s%s", tc.args, code, out, diag)
		}
	}
}

func TestORMClusterIdentityAndTimestampKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	testutil.WriteManifest(t, dir, "regions.yaml", "Resource", "region", `entity:
  name: CloudRegion
  source: {apiVersion: cloud.example/v1, kind: Region}`)
	testutil.WriteManifest(t, dir, "record.yaml", "Resource", "record", `entity:
  name: Record
  source: {apiVersion: cloud.example/v1, kind: Entry}
  id: [instant]
  properties: {instant: {type: timestamp, path: .spec.at}, region: {type: string, path: .spec.region}}
  associations:
    - name: location
      many-to-one: {entity: CloudRegion}
      join: {via: propertyRef, property: region}`)
	const data = `apiVersion: v1
kind: List
items:
- apiVersion: apiextensions.k8s.io/v1
  kind: CustomResourceDefinition
  metadata: {name: regions.cloud.example}
  spec: {group: cloud.example, scope: Cluster, names: {kind: Region, plural: regions}, versions: [{name: v1, served: true}]}
- {apiVersion: cloud.example/v1, kind: Region, metadata: {name: eu}}
- {apiVersion: cloud.example/v1, kind: Entry, metadata: {name: later}, spec: {at: '2025-01-01T00:00:00.1Z', region: eu}}
- {apiVersion: cloud.example/v1, kind: Entry, metadata: {name: earlier}, spec: {at: '2024-12-31T19:00:00-05:00', region: eu}}
`
	code, out, diag := runCLI(data, "query", "SELECT e.name,r.id FROM Record e JOIN e.location r ORDER BY e.instant", "-f", "-")
	if code != 0 || strings.Join(strings.Fields(out), " ") != "RESOURCE name id Region/eu eu ├── Entry/default/earlier earlier └── Entry/default/later later" {
		t.Fatalf("%d %s%s", code, out, diag)
	}
	duplicate := strings.Replace(data, "00:00:00.1Z", "00:00:00Z", 1)
	code, out, diag = runCLI(duplicate, "check", "-f", "-")
	if code != 1 || !strings.Contains(out, "duplicate entity id") {
		t.Fatalf("%d %s%s", code, out, diag)
	}
}
