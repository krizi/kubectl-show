package ormquery_test

import (
	"fmt"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/ormquery"
	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

func TestMappedQueryWithoutCLI(t *testing.T) {
	const mapping = `apiVersion: kubectl-orm.krizi.github.io/v1alpha1
kind: Resource
metadata:
  name: pod
spec:
  entity:
    name: Pod
    source:
      apiVersion: v1
      kind: Pod
    associations:
      - name: node
        many-to-one:
          apiVersion: v1
          kind: Node
        join:
          via: nameRef
          path: .spec.nodeName
`
	docs, err := manifest.ReadFS(fstest.MapFS{"pod/resource.yaml": {Data: []byte(mapping)}}, ".", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog, _, err := orm.CompileMappings([][]manifest.Document{docs})
	if err != nil {
		t.Fatal(err)
	}
	pod := testutil.Object(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, "team", "web")
	pod.Object["spec"] = map[string]any{"nodeName": "worker"}
	node := testutil.Object(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, "", "worker")
	snapshot, err := orm.NewLocalSnapshot(t.Context(), catalog, []*resource.Info{{Object: pod}, {Object: node}}, "team", "")
	if err != nil {
		t.Fatal(err)
	}
	engine := ormquery.Engine{Snapshot: snapshot, View: func(name string) (string, error) {
		if name != "assigned" {
			return "", fmt.Errorf("unknown view %q", name)
		}
		return "SELECT p.name AS pod, p.node.name AS node FROM Pod p", nil
	}}
	q, err := ormquery.Parse("FROM views.assigned")
	if err != nil {
		t.Fatal(err)
	}
	err = engine.Read(t.Context(), q, ormquery.Options{}, func(r ormquery.Result) error {
		if !slices.Equal(r.Columns, []string{"pod", "node"}) || !r.Rows.Next() {
			t.Fatalf("expected a pod and node, got columns %v", r.Columns)
		}
		var podName, nodeName string
		if err := r.Rows.Scan(&podName, &nodeName); err != nil {
			return err
		}
		if podName != "web" || nodeName != "worker" || r.Rows.Next() {
			t.Fatalf("unexpected join result for %s and %s", podName, nodeName)
		}
		return r.Rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "FROM Pod p JOIN p."
	_, _, matches := engine.Complete(prefix, len(prefix))
	if !slices.Contains(matches, "node") {
		t.Fatalf("missing mapped association in completion: %v", matches)
	}
	if _, ok := catalog.Resources[node.GroupVersionKind()]; ok {
		t.Fatal("offline input added a resource to the shared mapping catalog")
	}
}
