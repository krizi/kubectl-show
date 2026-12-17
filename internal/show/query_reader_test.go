package show

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/jsonpath"
)

var (
	readerPod           = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	readerSecret        = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	readerSTS           = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}
	readerCert          = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	readerIssuer        = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	readerClusterIssuer = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "ClusterIssuer"}
)

func readerFixture(t *testing.T, namespace string, handler http.HandlerFunc) *queryReader {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	cfg := &rest.Config{Host: s.URL, QPS: -1}
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk, plural := range map[schema.GroupVersionKind]string{
		readerCert: "certificates", readerIssuer: "issuers", readerClusterIssuer: "clusterissuers",
		readerSTS: "statefulsets", readerPod: "pods", readerSecret: "secrets",
	} {
		scope := meta.RESTScopeNamespace
		if gvk == readerClusterIssuer {
			scope = meta.RESTScopeRoot
		}
		group := gvk.GroupVersion()
		mapper.AddSpecific(gvk, group.WithResource(plural), group.WithResource(strings.ToLower(gvk.Kind)), scope)
	}
	return newQueryReader(dynamic.NewForConfigOrDie(cfg), metadata.NewForConfigOrDie(cfg), mapper, nil, 1, namespace)
}

func readerPath(t *testing.T, path string) []*jsonpath.JSONPath {
	t.Helper()
	p := jsonpath.New("relation").AllowMissingKeys(true)
	if err := p.Parse("{" + path + "}"); err != nil {
		t.Fatal(err)
	}
	return []*jsonpath.JSONPath{p}
}

func TestQueryReaderNamedReferenceFetchesMetadataAndPromotesOnce(t *testing.T) {
	var headers []string
	secret := testutil.Object(readerSecret, "app", "shared")
	secret.Object["data"] = map[string]any{"key": "eA=="}
	pod := testutil.Object(readerPod, "app", "web")
	pod.Object["spec"] = map[string]any{"refs": []any{"shared", "shared"}}
	q := readerFixture(t, "app", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/app/pods/web" {
			testutil.WriteJSON(w, pod)
			return
		}
		if r.URL.Path != "/api/v1/namespaces/app/secrets/shared" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		headers = append(headers, r.Header.Get("Accept"))
		testutil.WriteJSON(w, secret)
	})
	if _, err := q.Get(t.Context(), readerPod, "app", "web", true); err != nil {
		t.Fatal(err)
	}
	step := orm.Step{Edge: &orm.Association{From: readerPod, To: readerSecret, Via: "nameRef", Paths: readerPath(t, ".spec.refs[*]")}}
	for _, full := range []bool{false, false, true, true} {
		got, err := q.Related(context.Background(), pod, step, full)
		if err != nil || len(got) != 1 || got[0].GetName() != "shared" || got[0].GroupVersionKind() != readerSecret {
			t.Fatalf("related(%v) = %v, %v", full, got, err)
		}
		if _, present := got[0].Object["data"]; present != full {
			t.Fatalf("full=%v but data present=%v", full, present)
		}
	}
	if len(headers) != 2 || !strings.Contains(headers[0], "PartialObjectMetadata") || strings.Contains(headers[1], "PartialObjectMetadata") {
		t.Fatalf("requests Accept: %q", headers)
	}
}

func TestQueryReaderOwnerUIDAndScopedIssuer(t *testing.T) {
	ctx := context.Background()
	sts := testutil.Object(readerSTS, "app", "db")
	issuer := testutil.Object(readerIssuer, "app", "ca")
	cluster := testutil.Object(readerClusterIssuer, "", "ca")
	paths := map[string]*unstructured.Unstructured{
		"/apis/apps/v1/namespaces/app/statefulsets/db":       sts,
		"/apis/cert-manager.io/v1/namespaces/app/issuers/ca": issuer,
		"/apis/cert-manager.io/v1/clusterissuers/ca":         cluster,
	}
	count := 0
	q := readerFixture(t, "app", func(w http.ResponseWriter, r *http.Request) {
		if object := paths[r.URL.Path]; object != nil {
			count++
			testutil.WriteJSON(w, object)
			return
		}
		t.Errorf("unexpected lookup %s", r.URL.Path)
		w.WriteHeader(404)
	})
	pod := testutil.Object(readerPod, "app", "db-0")
	e := &orm.Association{From: readerSTS, To: readerPod, Via: "controllerOwner"}
	controller := true
	for _, uid := range []types.UID{"obsolete", sts.GetUID()} {
		pod.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "db", UID: uid, Controller: &controller}})
		got, err := q.Related(ctx, pod, orm.Step{Edge: e, Reverse: true}, false)
		if err != nil || (len(got) == 1) != (uid == sts.GetUID()) {
			t.Fatalf("owner UID %s = %v, %v", uid, got, err)
		}
	}
	refPaths := readerPath(t, ".spec.issuerRef")
	for _, tc := range []struct {
		name        string
		kind, group string
		target      schema.GroupVersionKind
		want        int
	}{
		{"defaulted", "", "", readerIssuer, 1}, {"notCluster", "", "", readerClusterIssuer, 0},
		{"external", "Issuer", "external.com", readerIssuer, 0}, {"cluster", "ClusterIssuer", "", readerClusterIssuer, 1},
	} {
		cert := testutil.Object(readerCert, "app", tc.name)
		cert.Object["spec"] = map[string]any{"issuerRef": map[string]any{"name": "ca", "kind": tc.kind, "group": tc.group}}
		edge := &orm.Association{From: readerCert, To: tc.target, Via: "objectRef", Paths: refPaths, DefaultKind: "Issuer", DefaultGroup: "cert-manager.io"}
		got, err := q.Related(ctx, cert, orm.Step{Edge: edge}, false)
		if err != nil || len(got) != tc.want {
			t.Fatalf("issuer %s = %v, %v", tc.name, got, err)
		}
	}
	if count != 3 {
		t.Fatalf("%d GETs", count)
	}
}

func TestQueryReaderReverseUsesPagedListOnce(t *testing.T) {
	edge := &orm.Association{From: readerCert, To: readerSecret, Via: "nameRef", Paths: readerPath(t, ".spec.secretName")}
	var seen []string
	q := readerFixture(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/cert-manager.io/v1/namespaces/app/certificates" || r.URL.Query().Get("limit") != "1" {
			t.Errorf("unexpected request %s", r.URL)
		}
		token := r.URL.Query().Get("continue")
		seen = append(seen, token)
		next, name := "", "second"
		if token == "" {
			next, name = "more", "first"
		}
		obj := testutil.Object(readerCert, "app", name)
		obj.Object["spec"] = map[string]any{"secretName": "tls"}
		testutil.WriteJSON(w, map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "CertificateList", "metadata": map[string]any{"continue": next}, "items": []any{obj}})
	})
	for _, secret := range []string{"tls", "other", "tls"} {
		got, err := q.Related(context.Background(), testutil.Object(readerSecret, "app", secret), orm.Step{Edge: edge, Reverse: true}, false)
		if err != nil || (secret == "tls" && len(got) != 2) || (secret == "other" && len(got) != 0) {
			t.Fatalf("reverse %s = %v, %v", secret, got, err)
		}
	}
	if len(seen) != 2 || seen[0] != "" || seen[1] != "more" {
		t.Fatalf("LIST calls %q", seen)
	}
}

func TestPrometheusNamespaceSelectorUsesAPILabelFilters(t *testing.T) {
	ns := schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}
	monitor := schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}
	source := testutil.Object(monitor.GroupVersion().WithKind("Prometheus"), "monitoring", "central")
	source.Object["spec"] = map[string]any{
		"serviceMonitorNamespaceSelector": map[string]any{"matchLabels": map[string]any{"scrape": "enabled"}},
		"serviceMonitorSelector":          map[string]any{"matchLabels": map[string]any{"app": "web"}},
	}
	namespaceLists := 0
	q := readerFixture(t, "", func(w http.ResponseWriter, r *http.Request) {
		filter := r.URL.Query().Get("labelSelector")
		switch r.URL.Path {
		case "/api/v1/namespaces":
			namespaceLists++
			if filter != "scrape=enabled" || !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") {
				t.Errorf("namespace discovery: selector %q, accept %q", filter, r.Header.Get("Accept"))
			}
			testutil.WriteJSON(w, map[string]any{"apiVersion": "v1", "kind": "NamespaceList", "items": []any{testutil.Object(ns, "", "team")}})
		case "/apis/monitoring.coreos.com/v1/namespaces/team/servicemonitors":
			if filter != "app=web" {
				t.Errorf("monitor selector %q", filter)
			}
			testutil.WriteJSON(w, map[string]any{"apiVersion": "monitoring.coreos.com/v1", "kind": "ServiceMonitorList", "items": []any{testutil.Object(monitor, "team", "web")}})
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	q.Mappings[ns] = &meta.RESTMapping{GroupVersionKind: ns, Resource: ns.GroupVersion().WithResource("namespaces"), Scope: meta.RESTScopeRoot}
	q.Mappings[monitor] = &meta.RESTMapping{GroupVersionKind: monitor, Resource: monitor.GroupVersion().WithResource("servicemonitors"), Scope: meta.RESTScopeNamespace}
	path, err := orm.CompileSelectorPath("monitors", ".spec.serviceMonitorSelector")
	if err != nil {
		t.Fatal(err)
	}
	step := orm.Step{Edge: &orm.Association{From: source.GroupVersionKind(), To: monitor, Via: "labelSelector",
		SelectorPaths: []orm.SelectorPath{path}, Namespaces: &orm.SelectorNamespaces{Selector: []string{"spec", "serviceMonitorNamespaceSelector"}},
	}}
	for i := range 3 {
		if i == 2 {
			q.reset()
		}
		got, err := q.Related(context.Background(), source, step, true)
		if err != nil || len(got) != 1 || got[0].GetNamespace() != "team" {
			t.Fatalf("monitor discovery: %v, %v", got, err)
		}
	}
	if namespaceLists != 2 {
		t.Fatalf("expected one namespace lookup per snapshot, got %d", namespaceLists)
	}
}

func TestQueryReaderFilteredCollectionNeverReplacesAnUnfilteredOne(t *testing.T) {
	ctx := context.Background()
	var selectors []string
	q := readerFixture(t, "app", func(w http.ResponseWriter, r *http.Request) {
		selector := r.URL.Query().Get("labelSelector")
		selectors = append(selectors, selector)
		objects := []*unstructured.Unstructured{testutil.Object(readerPod, "app", "db-0")}
		if selector == "" {
			objects = append(objects, testutil.Object(readerPod, "app", "db-1"))
		}
		testutil.WriteJSON(w, map[string]any{"apiVersion": "v1", "kind": "PodList", "items": objects})
	})
	for _, tc := range []struct {
		selector string
		count    int
	}{{"app=db", 1}, {"", 2}, {"", 2}, {"app=db", 1}} {
		items, err := q.Selected(ctx, readerPod, "app", true, metav1.ListOptions{LabelSelector: tc.selector})
		if err != nil || len(items) != tc.count {
			t.Fatalf("selector %q returned %d items, %v", tc.selector, len(items), err)
		}
	}
	if strings.Join(selectors, "|") != "app=db|" {
		t.Fatalf("LIST selectors: %v", selectors)
	}
}

func TestFilteredListCacheScopeAndPromotion(t *testing.T) {
	var calls int
	q := readerFixture(t, "", func(w http.ResponseWriter, r *http.Request) {
		calls++
		pod := testutil.Object(readerPod, "app", "web")
		pod.Object["spec"] = map[string]any{"nodeName": "worker"}
		testutil.WriteJSON(w, map[string]any{"apiVersion": "v1", "kind": "PodList", "items": []any{pod}})
	})
	list := func(ns string, full bool, options metav1.ListOptions, wantCalls int) {
		t.Helper()
		items, err := q.Selected(t.Context(), readerPod, ns, full, options)
		if err != nil || len(items) != 1 || calls != wantCalls || (full && items[0].Object["spec"] == nil) {
			t.Fatalf("ns=%s full=%v opts=%+v: %v, %d requests, %v", ns, full, options, items, calls, err)
		}
	}
	filter := metav1.ListOptions{LabelSelector: "app=web", FieldSelector: "spec.nodeName=worker"}
	list("app", false, filter, 1)
	list("app", false, filter, 1)
	list("app", true, filter, 2)
	list("app", false, filter, 2)
	list("other", true, filter, 3)
	list("app", true, metav1.ListOptions{LabelSelector: filter.LabelSelector}, 4)
	q.reset()
	list("app", true, filter, 5)
	filter.ResourceVersion = "42"
	list("app", true, filter, 6)
	list("app", true, filter, 7)
}

func TestQueryReaderClusterIssuerReverseLookupUsesAnchorNamespace(t *testing.T) {
	for _, ns := range []string{"workers", ""} {
		t.Run("namespace="+ns, func(t *testing.T) {
			q := readerFixture(t, ns, func(w http.ResponseWriter, r *http.Request) {
				want := "/apis/cert-manager.io/v1/"
				if ns != "" {
					want += "namespaces/" + ns + "/"
				}
				if r.URL.Path != want+"certificates" {
					t.Errorf("path %s", r.URL.Path)
				}
				namespaces := []string{"workers"}
				if ns == "" {
					namespaces = append(namespaces, "other")
				}
				var certificates []*unstructured.Unstructured
				for _, namespace := range namespaces {
					for _, kind := range []string{"Issuer", "ClusterIssuer"} {
						c := testutil.Object(readerCert, namespace, "web-"+kind)
						c.Object["spec"] = map[string]any{"issuerRef": map[string]any{"kind": kind, "name": "ca"}}
						certificates = append(certificates, c)
					}
				}
				testutil.WriteJSON(w, map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "CertificateList", "items": certificates})
			})
			edge := &orm.Association{From: readerCert, To: readerClusterIssuer, Via: "objectRef", Paths: readerPath(t, ".spec.issuerRef"), DefaultKind: "Issuer", DefaultGroup: "cert-manager.io"}
			found, err := q.Related(context.Background(), testutil.Object(readerClusterIssuer, "", "ca"), orm.Step{Edge: edge, Reverse: true}, false)
			want := 2
			if ns != "" {
				want = 1
			}
			if err != nil || len(found) != want {
				t.Fatalf("objects = %v, %v", found, err)
			}
			for _, o := range found {
				if o.GetName() != "web-ClusterIssuer" {
					t.Fatalf("wrong reference %s", o.GetName())
				}
			}
		})
	}
}

func TestQueryReaderMissingAndDeniedReferences(t *testing.T) {
	hits := map[string]int{}
	q := readerFixture(t, "app", func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		code, reason := 404, "NotFound"
		if strings.HasSuffix(r.URL.Path, "/denied") {
			code, reason = 403, "Forbidden"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		testutil.WriteJSON(w, map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "code": code, "reason": reason, "message": reason})
	})
	ctx := context.Background()
	pod := testutil.Object(readerPod, "app", "db")
	edge := &orm.Association{From: readerPod, To: readerSecret, Via: "nameRef", Paths: readerPath(t, ".ref")}
	for _, name := range []string{"missing", "missing", "missing", "denied"} {
		pod.Object["ref"] = name
		if name == "denied" {
			q.reset()
			if _, err := q.Get(ctx, readerSecret, "app", "missing", true); !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		got, err := q.Related(ctx, pod, orm.Step{Edge: edge}, false)
		if name == "denied" {
			if !apierrors.IsForbidden(err) {
				t.Fatal(err)
			}
		} else if err != nil || len(got) != 0 {
			t.Fatalf("dangling ref %v %v", got, err)
		}
	}
	if hits["/api/v1/namespaces/app/secrets/missing"] != 2 || hits["/api/v1/namespaces/app/secrets/denied"] != 1 {
		t.Fatalf("unnecessary lookups: %v", hits)
	}
	if _, err := q.Get(ctx, readerSecret, "app", "two/names", false); err == nil {
		t.Fatal("accepted an invalid reference name")
	}
	if _, err := q.Get(ctx, readerSecret, "", "key", true); err == nil {
		t.Fatal("namespaced lookup without a namespace")
	}
}

func TestQueryReaderRejectsControlCharactersBeforeRequests(t *testing.T) {
	calls := 0
	q := readerFixture(t, "app", func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.NotFound(w, r)
	})
	ctx := context.Background()
	for _, s := range []string{"line\nbreak", "bad\x1b[1m", "bad\u0085ref"} {
		_, byName := q.Get(ctx, readerSecret, "app", s, true)
		_, byNamespace := q.Get(ctx, readerSecret, s, "ok", false)
		_, collection := q.Selected(ctx, readerSecret, s, false, metav1.ListOptions{})
		for _, err := range []error{byName, byNamespace, collection} {
			if err == nil || !strings.Contains(err.Error(), "invalid") || strings.ContainsFunc(err.Error(), unicode.IsControl) {
				t.Errorf("expected one-line validation error for %q, got %v", s, err)
			}
		}
	}
	if calls != 0 {
		t.Errorf("sent %d HTTP requests for invalid references", calls)
	}
}

func TestQueryReaderControllerChildrenCanBePromotedFromMetadata(t *testing.T) {
	ctx := context.Background()
	owner := testutil.Object(readerSTS, "app", "db")
	controller := true
	child := testutil.Object(readerPod, "app", "db-0")
	child.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "db", UID: owner.GetUID(), Controller: &controller}})
	unrelated := child.DeepCopy()
	unrelated.SetName("new-owner")
	unrelated.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "db", UID: "new-uid", Controller: &controller}})
	var requests []string
	q := readerFixture(t, "app", func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/namespaces/app/pods":
			if !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") {
				t.Error("expected metadata LIST for owner references")
			}
			testutil.WriteJSON(w, map[string]any{"apiVersion": "v1", "kind": "PodList", "items": []any{unrelated, child}})
		case "/api/v1/namespaces/app/pods/db-0":
			full := child.DeepCopy()
			full.Object["spec"] = map[string]any{"secret": "shared"}
			testutil.WriteJSON(w, full)
		case "/api/v1/namespaces/app/secrets/shared":
			testutil.WriteJSON(w, testutil.Object(readerSecret, "app", "shared"))
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	children := orm.Step{Edge: &orm.Association{From: readerSTS, To: readerPod, Via: "controllerOwner"}}
	got, err := q.Related(ctx, owner, children, false)
	if err != nil || len(got) != 1 || got[0].GetName() != "db-0" {
		t.Fatalf("children %v, %v", got, err)
	}
	paths := readerPath(t, ".spec.secret")
	step := orm.Step{Edge: &orm.Association{From: readerPod, To: readerSecret, Variants: []*orm.Association{
		{From: readerPod, To: readerSecret, Via: "nameRef", Paths: paths}, {From: readerPod, To: readerSecret, Via: "nameRef", Paths: paths},
	}}}
	secrets, err := q.Related(ctx, got[0], step, false)
	if err != nil || len(secrets) != 1 || secrets[0].GetName() != "shared" {
		t.Fatalf("secret after promotion %v, %v", secrets, err)
	}
	got, err = q.Related(ctx, owner, children, true)
	if err != nil || len(got) != 1 || got[0].Object["spec"] == nil || len(requests) != 3 {
		t.Fatalf("full children %v, %v after %v", got, err, requests)
	}
}

func TestQueryReaderRejectsMalformedReferenceWithoutPrintingItsContents(t *testing.T) {
	for _, value := range []any{
		"private-value",
		map[string]any{"name": []any{"private-value"}},
		map[string]any{"name": "cert", "kind": []any{"private-value"}},
		map[string]any{"name": "cert", "group": []any{"private-value"}},
	} {
		if _, _, err := orm.ReadObjectRef(value, "cert-manager.io", "Issuer"); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Errorf("unexpected objectRef diagnostic: %v", err)
		}
	}
	edge := &orm.Association{Via: "nameRef", Paths: readerPath(t, ".bad")}
	obj := testutil.Object(readerCert, "app", "test")
	obj.Object["bad"] = map[string]any{"field": "private-value"}
	if _, err := edge.References(obj); err == nil || strings.Contains(err.Error(), "private-value") {
		t.Errorf("unexpected nameRef diagnostic: %v", err)
	}
}
