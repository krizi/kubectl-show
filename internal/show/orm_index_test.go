package show

import (
	"fmt"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/ormquery"
	"github.com/krizi/kubectl-orm/internal/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

func TestORMReverseIndexForOfflineOwners(t *testing.T) {
	c, err := testCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	deployment := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	replicaSet := deployment.GroupVersion().WithKind("ReplicaSet")
	var infos []*resource.Info
	controller := true
	for i := 0; i < 750; i++ {
		owner := testutil.Object(deployment, "team", fmt.Sprintf("deploy-%d", i))
		infos = append(infos, &resource.Info{Object: owner})
		for j := 0; j < 2; j++ {
			rs := testutil.Object(replicaSet, "team", fmt.Sprintf("rs-%d-%d", i, j))
			rs.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: owner.GetName(), UID: owner.GetUID(), Controller: &controller}})
			infos = append(infos, &resource.Info{Object: rs})
		}
	}
	snapshot, err := orm.NewLocalSnapshot(t.Context(), &c.Catalog, infos, "team", "")
	if err != nil {
		t.Fatal(err)
	}
	s := c.querySnapshot(snapshot)
	query, err := ormquery.Parse("SELECT count(*) AS total FROM Deployment d JOIN d.replicasets rs")
	if err != nil {
		t.Fatal(err)
	}
	var rows strings.Builder
	if err := s.queryRows(t.Context(), query, &rows, false, false, nil); err != nil {
		t.Fatal(err)
	}
	testutil.CheckRows(t, rows.String(), "total\n1500")
}
