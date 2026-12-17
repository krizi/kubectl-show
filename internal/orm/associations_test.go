package orm

import (
	"fmt"
	"testing"

	"github.com/krizi/kubectl-orm/internal/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

func TestOwnersReuseVersionedReverseIndex(t *testing.T) {
	deployment := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	replicas := deployment.GroupVersion().WithKind("ReplicaSet")
	edge := &Association{ID: "replicasets", From: deployment, To: replicas, Via: "controllerOwner", Cardinality: "one-to-many"}
	catalog := &Catalog{RelationsByKind: RelationCatalog{deployment: {edge}}}
	var infos []*resource.Info
	controller := true
	for i := range 3 {
		owner := testutil.Object(deployment, "team", fmt.Sprintf("deploy-%d", i))
		infos = append(infos, &resource.Info{Object: owner})
		for j := range 2 {
			child := testutil.Object(replicas, "team", fmt.Sprintf("rs-%d-%d", i, j))
			child.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: owner.GetName(), UID: owner.GetUID(), Controller: &controller}})
			infos = append(infos, &resource.Info{Object: child})
		}
	}
	snapshot, err := NewLocalSnapshot(t.Context(), catalog, infos, "team", "")
	if err != nil {
		t.Fatal(err)
	}
	owners, err := snapshot.Objects(t.Context(), deployment)
	if err != nil {
		t.Fatal(err)
	}
	if len(owners) != 3 {
		t.Fatalf("got %d owners", len(owners))
	}
	for _, owner := range owners {
		children, err := snapshot.Step(t.Context(), owner, Step{Edge: edge})
		if err != nil || len(children) != 2 {
			t.Fatalf("%s has %d children: %v", owner.GetName(), len(children), err)
		}
	}
	if len(snapshot.indexes) != 1 {
		t.Fatalf("built %d reverse indexes for one version", len(snapshot.indexes))
	}
	alternate := deployment.GroupKind().WithVersion("v1beta1")
	first := snapshot.VersionedStep(Step{Edge: edge}, alternate, replicas)
	reverse := snapshot.VersionedStep(Step{Edge: edge, Reverse: true}, replicas, alternate)
	if first.Edge == edge || first.Edge.From != alternate || first.Edge != reverse.Edge {
		t.Fatal("opposite traversals did not reuse the version-bound association")
	}
}
