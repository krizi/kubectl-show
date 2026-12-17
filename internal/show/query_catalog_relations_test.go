package show

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestSelectorTraversalInBothDirections(t *testing.T) {
	path, err := orm.CompileSelectorPath("workloads", ".selector")
	if err != nil {
		t.Fatal(err)
	}
	selector := map[string]any{"matchExpressions": []any{map[string]any{
		"key": "tier", "operator": "In", "values": []any{"frontend", "backend"},
	}}}
	service := func(name string, value any) *unstructured.Unstructured {
		obj := testutil.Object(readerCert, "shop", name)
		if value != nil {
			obj.Object["selector"] = value
		}
		return obj
	}
	pod := testutil.Object(readerPod, "shop", "web")
	pod.SetLabels(map[string]string{"tier": "frontend"})
	flat := service("flat", map[string]any{"tier": "frontend"})
	expr := service("expr", selector)
	empty := service("empty", map[string]any{})
	all := []*unstructured.Unstructured{flat, expr, empty, service("missing", nil), service("other", map[string]any{"tier": "other"})}
	var filters []string
	q := readerFixture(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/shop/pods":
			filters = append(filters, r.URL.Query().Get("labelSelector"))
			testutil.WriteJSON(w, map[string]any{"apiVersion": "v1", "kind": "PodList", "items": []any{pod}})
		case "/apis/cert-manager.io/v1/namespaces/shop/certificates":
			testutil.WriteJSON(w, map[string]any{"apiVersion": readerCert.GroupVersion().String(), "kind": "CertificateList", "items": all})
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	})
	for _, emptyMatchesAll := range []bool{false, true} {
		edge := &orm.Association{ID: "workloads", Via: "labelSelector", From: readerCert, To: readerPod, SelectorPaths: []orm.SelectorPath{path}, EmptyMatchesAll: emptyMatchesAll}
		for _, source := range all[:4] {
			got, err := q.Related(context.Background(), source, orm.Step{Edge: edge}, true)
			want := source == flat || source == expr || source == empty && emptyMatchesAll
			if err != nil || (len(got) == 1) != want {
				t.Fatalf("forward %s emptyMatchesAll=%v: %v, %v", source.GetName(), emptyMatchesAll, got, err)
			}
		}
		got, err := q.Related(context.Background(), pod, orm.Step{Edge: edge, Reverse: true}, true)
		want := []string{"flat", "expr"}
		if emptyMatchesAll {
			want = append(want, "empty")
		}
		var names []string
		for _, candidate := range got {
			names = append(names, candidate.GetName())
		}
		if err != nil || !slices.Equal(names, want) {
			t.Fatalf("reverse emptyMatchesAll=%v: %v, %v", emptyMatchesAll, names, err)
		}
	}
	if !slices.Equal(filters, []string{"tier=frontend", "tier in (backend,frontend)", ""}) {
		t.Fatalf("server-side LIST filters: %v", filters)
	}
	edge := &orm.Association{ID: "workloads", SelectorPaths: []orm.SelectorPath{path}}
	_, err = edge.Selectors(service("bad", map[string]any{"tier": []any{"sensitive"}}))
	if err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unexpected malformed selector diagnostic: %v", err)
	}
}

func TestTypedReferenceIdentityAndRowProjection(t *testing.T) {
	kind := schema.GroupVersionKind{Group: "colors.example.org", Version: "v1", Kind: "ColorBook"}
	target := testutil.Object(kind, "target", "set")
	source := testutil.Object(readerCert, "source", "request")
	path := "/apis/colors.example.org/v1/namespaces/target/palettes/set"
	q := readerFixture(t, "source", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		testutil.WriteJSON(w, target)
	})
	gv := kind.GroupVersion()
	q.Mapper.(*meta.DefaultRESTMapper).AddSpecific(kind, gv.WithResource("palettes"), gv.WithResource("palette"), meta.RESTScopeNamespace)
	edge := &orm.Association{From: readerCert, To: kind, ID: "colors", Via: "objectRef", Paths: readerPath(t, ".ref")}
	v, err := orm.CompileRowValue(orm.RowValueSpec{Relation: "colors", TargetPath: ".metadata.namespace"}, nil, []*orm.Association{edge}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		fields   map[string]any
		matches  bool
		replaced bool
	}{
		{"group-kind", map[string]any{"group": kind.Group, "kind": kind.Kind}, true, false},
		{"version-alias", map[string]any{"apiVersion": kind.Group + "/v1beta1", "kind": kind.Kind}, true, false},
		{"actual-plural", map[string]any{"apiGroup": kind.Group, "resource": "palettes"}, true, false},
		{"guessed-plural", map[string]any{"apiGroup": kind.Group, "resource": "colorbooks"}, false, false},
		{"other-group", map[string]any{"apiVersion": "v1", "kind": kind.Kind}, false, false},
		{"other-kind", map[string]any{"apiVersion": gv.String(), "kind": "Other"}, false, false},
		{"no-kind-or-resource", map[string]any{"group": kind.Group}, false, false},
		{"stale-uid", map[string]any{"apiGroup": kind.Group, "resource": "palettes", "uid": "old"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := tc.fields
			ref["name"], ref["namespace"] = target.GetName(), target.GetNamespace()
			if _, exists := ref["uid"]; !exists {
				ref["uid"] = string(target.GetUID())
			}
			source.Object["ref"] = ref
			got, err := q.Related(context.Background(), source, orm.Step{Edge: edge}, true)
			if err != nil || (len(got) == 1) != tc.matches {
				t.Fatalf("query matched %v, %v", got, err)
			}
			cells, matched, err := v.RelatedCells(context.Background(), source, source.Object, q, false)
			if tc.replaced {
				if err == nil || !strings.Contains(err.Error(), "replaced") || len(cells) != 0 {
					t.Fatalf("projected replaced object: %v, %v", cells, err)
				}
			} else if err != nil || matched != tc.matches || tc.matches && (len(cells) != 1 || cells[0].Value != "target") {
				t.Fatalf("projection matched=%v: %v, %v", matched, cells, err)
			}
		})
	}
}

func TestReverseReferencesLimitCandidateNamespacesAndCheckUID(t *testing.T) {
	for _, useBinding := range []bool{false, true} {
		edge := &orm.Association{ID: "depends", Via: "objectRef", From: readerCert, To: readerPod, Paths: readerPath(t, ".ref")}
		if useBinding {
			edge.Via = "nameRef"
			var err error
			edge.Bind, err = (orm.BindingSpec{Path: ".ref", Name: ".name", Namespace: ".namespace", UID: ".uid"}).Compile()
			if err != nil {
				t.Fatal(err)
			}
		}
		target := testutil.Object(readerPod, "destination", "web")
		for _, scope := range []string{"team", ""} {
			path := "/apis/cert-manager.io/v1/"
			namespaces := []string{"team"}
			if scope != "" {
				path += "namespaces/" + scope + "/"
			} else {
				namespaces = append(namespaces, "second")
			}
			q := readerFixture(t, scope, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path+"certificates" {
					t.Errorf("candidate namespace scope %q, requested %s", scope, r.URL)
				}
				var candidates []*unstructured.Unstructured
				for _, ns := range namespaces {
					for _, which := range []string{"matching", "wrong-namespace", "recreated", "implicit-namespace"} {
						source := testutil.Object(readerCert, ns, which)
						ref := map[string]any{"apiVersion": "v1", "kind": "Pod", "name": "web", "namespace": "destination", "uid": string(target.GetUID())}
						switch which {
						case "wrong-namespace":
							ref["namespace"] = "elsewhere"
						case "recreated":
							ref["uid"] = "old"
						case "implicit-namespace":
							delete(ref, "namespace")
						}
						source.Object["ref"] = ref
						candidates = append(candidates, source)
					}
				}
				testutil.WriteJSON(w, map[string]any{"apiVersion": readerCert.GroupVersion().String(), "kind": "CertificateList", "items": candidates})
			})
			got, err := q.Related(context.Background(), target, orm.Step{Edge: edge, Reverse: true}, false)
			if err != nil || len(got) != len(namespaces) {
				t.Fatalf("binding=%v namespace=%q: %v, %v", useBinding, scope, got, err)
			}
			for i, object := range got {
				if object.GetName() != "matching" || object.GetNamespace() != namespaces[i] {
					t.Errorf("wrong referrer %s/%s", object.GetNamespace(), object.GetName())
				}
			}
		}
	}
}

func TestClusterReferenceRequiresAnEmptyTargetNamespace(t *testing.T) {
	target := testutil.Object(readerClusterIssuer, "", "ca")
	good, bad := testutil.Object(readerCert, "team", "valid"), testutil.Object(readerCert, "team", "mismatched")
	for _, object := range []*unstructured.Unstructured{good, bad} {
		ref := map[string]any{"apiVersion": readerClusterIssuer.GroupVersion().String(), "kind": readerClusterIssuer.Kind, "name": "ca", "uid": string(target.GetUID())}
		if object == bad {
			ref["namespace"] = "team"
		}
		object.Object["ref"] = ref
	}
	q := readerFixture(t, "team", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/cert-manager.io/v1/namespaces/team/certificates" {
			t.Errorf("unexpected read %s", r.URL)
		}
		testutil.WriteJSON(w, map[string]any{"apiVersion": readerCert.GroupVersion().String(), "kind": "CertificateList", "items": []any{good, bad}})
	})
	edge := &orm.Association{ID: "ca", From: readerCert, To: readerClusterIssuer, Via: "objectRef", Paths: readerPath(t, ".ref")}
	if got, err := q.Related(context.Background(), bad, orm.Step{Edge: edge}, true); err != nil || len(got) != 0 {
		t.Fatalf("namespaced reference resolved to a cluster target: %v, %v", got, err)
	}
	v, err := orm.CompileRowValue(orm.RowValueSpec{Relation: "ca", TargetPath: ".metadata.name"}, nil, []*orm.Association{edge}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, matched, err := v.RelatedCells(context.Background(), bad, bad.Object, q, false); err != nil || matched {
		t.Fatalf("namespaced reference resolved in a view: %v, %v", matched, err)
	}
	if got, err := q.Related(context.Background(), target, orm.Step{Edge: edge, Reverse: true}, true); err != nil || len(got) != 1 || got[0].GetName() != "valid" {
		t.Fatalf("reverse cluster reference matched %v, %v", got, err)
	}
}

func TestOpenReferencesExpandAgainstDeclaredAndServedTypes(t *testing.T) {
	snapshot := schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	hpa := schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}
	event := schema.GroupVersionKind{Version: "v1", Kind: "Event"}
	rels := orm.RelationCatalog{readerPod: nil, readerSecret: nil, readerSTS: nil}
	for _, tc := range []struct {
		source      schema.GroupVersionKind
		id          string
		exclude     []string
		match       []orm.TargetGroupKind
		subresource string
	}{
		{readerPod, "noncore", []string{""}, nil, ""},
		{readerSecret, "snapshots", nil, []orm.TargetGroupKind{{Group: snapshot.Group, Kind: snapshot.Kind}}, ""},
		{hpa, "scalable", nil, nil, "scale"},
		{event, "object", nil, nil, ""},
	} {
		s := orm.RelationSpec{ID: tc.id, Via: "objectRef", Path: ".ref"}
		s.To.Any, s.To.ExcludeGroups, s.To.MatchKinds, s.To.Subresource = true, tc.exclude, tc.match, tc.subresource
		edges, err := s.Compile(tc.source, nil)
		if err != nil {
			t.Fatal(err)
		}
		rels[tc.source] = edges
	}
	for _, extra := range [][]schema.GroupVersionKind{nil, {snapshot}} {
		g := rels.GraphWithSubresources(func(k schema.GroupVersionKind, subresource string) bool {
			return k == readerSTS && subresource == "scale"
		}, extra...)
		for _, tc := range []struct {
			from, to schema.GroupVersionKind
			allowed  bool
		}{
			{readerPod, readerPod, false}, {readerPod, readerSecret, false}, {readerPod, readerSTS, true},
			{readerSecret, snapshot, len(extra) > 0}, {readerSecret, readerSTS, false},
			{hpa, readerSTS, true}, {hpa, readerPod, false},
			{event, readerPod, true}, {event, snapshot, len(extra) > 0},
		} {
			forward := g.Routes(tc.from, tc.to, orm.ForwardOnly)
			reverse := g.Routes(tc.to, tc.from, orm.ReverseOnly)
			if (len(forward) == 1 && len(forward[0]) == 1) != tc.allowed ||
				(len(reverse) == 1 && len(reverse[0]) == 1) != tc.allowed {
				t.Errorf("extra=%v: %s -> %s: forward %v reverse %v", extra, tc.from.Kind, tc.to.Kind, forward, reverse)
			}
		}
	}
	for _, edge := range []*orm.Association{{Via: "labelSelector"}, {Via: "objectRef", AnyTarget: true}} {
		edge.ID = "multiple"
		_, err := orm.CompileRowValue(orm.RowValueSpec{Relation: edge.ID, TargetPath: ".metadata.name"}, nil, []*orm.Association{edge}, false)
		if err == nil {
			t.Errorf("accepted a projected row requiring an undetermined %s target", edge.Via)
		}
	}
}

func TestBoundNamespaceFallbackUsesTheRootAndSkipsUnboundVolumes(t *testing.T) {
	spec := orm.RelationSpec{ID: "storage-secret", Via: "nameRef", Bind: &orm.BindingSpec{
		Path: ".azureFile", Name: ".secretName", Namespace: ".secretNamespace", NamespaceFallback: ".spec.claimRef.namespace",
	}}
	spec.To.KindSpec = orm.KindSpec{APIVersion: "v1", Kind: "Secret"}
	edges, err := spec.Compile(readerClusterIssuer, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := testutil.Object(readerSecret, "claimed", "storage")
	q := readerFixture(t, "other", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/claimed/secrets/storage" {
			t.Errorf("unexpected request %s", r.URL)
		}
		testutil.WriteJSON(w, target)
	})
	root := testutil.Object(readerClusterIssuer, "", "volume")
	source := map[string]any{"secretName": "storage"}
	root.Object["azureFile"] = source
	related, err := q.Related(context.Background(), root, orm.Step{Edge: edges[0]}, true)
	if err != nil || len(related) != 0 {
		t.Fatalf("unbound volume resolved: %v, %v", related, err)
	}
	root.Object["spec"] = map[string]any{"claimRef": map[string]any{"namespace": "claimed"}}
	related, err = q.Related(context.Background(), root, orm.Step{Edge: edges[0]}, true)
	if err != nil || len(related) != 1 || related[0].GetUID() != target.GetUID() {
		t.Fatalf("bound volume's Secret = %v, %v", related, err)
	}
	source["secretNamespace"] = "explicit"
	ref, found, err := edges[0].BindingAt(root.Object, root.Object, true)
	if err != nil || !found || ref.Namespace != "explicit" {
		t.Fatalf("explicit namespace: %+v, %v", ref, err)
	}
}

func TestStorageClassProvisionerFiltersPluginIDsInBothDirections(t *testing.T) {
	c, err := testCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	gv := schema.GroupVersion{Group: "storage.k8s.io", Version: "v1"}
	storage, driver := gv.WithKind("StorageClass"), gv.WithKind("CSIDriver")
	var relation *orm.Association
	for _, edge := range c.RelationsByKind[storage] {
		if edge.To == driver {
			relation = edge
		}
	}
	if relation == nil {
		t.Fatal("missing StorageClass.provisioner relation to CSIDriver")
	}
	target := testutil.Object(driver, "", "disk.csi.example.org")
	var classes []*unstructured.Unstructured
	for name, provisioner := range map[string]string{"ssd": target.GetName(), "static": "kubernetes.io/no-provisioner", "in-tree": "kubernetes.io/gce-pd"} {
		class := testutil.Object(storage, "", name)
		class.Object["provisioner"] = provisioner
		classes = append(classes, class)
	}
	var reads []string
	q := readerFixture(t, "team", func(w http.ResponseWriter, r *http.Request) {
		reads = append(reads, r.URL.Path)
		switch r.URL.Path {
		case "/apis/storage.k8s.io/v1/csidrivers/disk.csi.example.org":
			testutil.WriteJSON(w, target)
		case "/apis/storage.k8s.io/v1/storageclasses":
			testutil.WriteJSON(w, map[string]any{"apiVersion": gv.String(), "kind": "StorageClassList", "items": classes})
		default:
			t.Errorf("unexpected lookup %s", r.URL)
			w.WriteHeader(404)
		}
	})
	mapper := q.Mapper.(*meta.DefaultRESTMapper)
	mapper.AddSpecific(storage, gv.WithResource("storageclasses"), gv.WithResource("storageclass"), meta.RESTScopeRoot)
	mapper.AddSpecific(driver, gv.WithResource("csidrivers"), gv.WithResource("csidriver"), meta.RESTScopeRoot)
	for _, class := range classes {
		got, err := q.Related(context.Background(), class, orm.Step{Edge: relation}, true)
		if err != nil || (len(got) == 1) != (class.GetName() == "ssd") {
			t.Errorf("StorageClass %s: drivers %v, %v", class.GetName(), got, err)
		}
	}
	got, err := q.Related(context.Background(), target, orm.Step{Edge: relation, Reverse: true}, true)
	if err != nil || len(got) != 1 || got[0].GetName() != "ssd" || len(reads) != 2 {
		t.Errorf("reverse storage classes %v, %v; read paths %v", got, err, reads)
	}
}

func TestRoutePrefersConcretePathsAndRestrictsHiddenVariants(t *testing.T) {
	apps := schema.GroupVersion{Group: "apps", Version: "v1"}
	deploy, rs := apps.WithKind("Deployment"), apps.WithKind("ReplicaSet")
	ctxOnly := &orm.Association{ID: "template", From: deploy, To: readerPod, ExplicitOnly: true}
	regular := &orm.Association{ID: "owned", From: rs, To: readerPod}
	rels := orm.RelationCatalog{
		deploy: {{ID: "owned", From: deploy, To: rs}, ctxOnly, {ID: "cross", From: deploy, To: readerIssuer}},
		rs:     {regular, {ID: "other", From: rs, To: readerPod, ExplicitOnly: true}},
		readerPod: {{ID: "mixed", From: readerPod, To: readerIssuer}, {ID: "secret", From: readerPod, To: readerSecret},
			{ID: "open", From: readerPod, AnyTarget: true, ExplicitOnly: true}},
		readerCert: {{ID: "secret", From: readerCert, To: readerSecret}},
	}
	g := rels.Graph()
	for _, direction := range []orm.RouteDirection{orm.EitherDirection, orm.ForwardOnly} {
		routes := g.Routes(deploy, readerPod, direction)
		if len(routes) != 1 || len(routes[0]) != 2 || routes[0][0].Target() != rs || routes[0][1].Edge != regular {
			t.Fatalf("expected the directed path across ReplicaSet and only its implicit variant: %v", routes)
		}
	}
	// A direct named step unions every matching relation to its target.
	routes := g.Routes(rs, readerPod, orm.ForwardOnly)
	if len(routes) != 1 || len(routes[0]) != 1 || len(routes[0][0].Edge.Variants) != 2 {
		t.Fatalf("missing named-step variant: %v", routes)
	}
	// Pod's open reference can in principle name a Certificate. The shared
	// Secret is the actual route between their declared resource types.
	routes = g.Routes(readerPod, readerCert, orm.EitherDirection)
	if len(routes) != 1 || len(routes[0]) != 2 || routes[0][0].Target() != readerSecret || !routes[0][1].Reverse {
		t.Fatalf("selected open reference instead of the shared Secret: %v", routes)
	}
	routes = g.Routes(readerPod, readerCert, orm.ForwardOnly)
	if len(routes) != 1 || len(routes[0]) != 1 || !routes[0][0].Edge.AnyTarget {
		t.Fatalf("explicit arrow did not select the open forward reference: %v", routes)
	}
	if len(g.ShortestRoutes(readerPod, readerCert, orm.ForwardOnly)) != 0 {
		t.Fatal("open reference was available to implicit intermediates")
	}
}
