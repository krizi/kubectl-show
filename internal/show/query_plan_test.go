package show

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/pluginconfig"
	"github.com/krizi/kubectl-orm/internal/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestResourceDirectoryViewsFollowExactKind(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "resource/additional/resource.yaml", "Resource", "additional", "resource: {apiVersion: v1, kind: Pod}")
	testutil.WriteView(t, dir, "resource/additional/image.yaml", "v1", "Pod", "image", "columns: [{header: LOCALIMAGE, path: .image}]")
	testutil.WriteView(t, dir, "resource/additional/extra.yaml", "v1", "Pod", "extra", "columns: [{header: EXTRA, path: .extra}]")
	testutil.WriteManifest(t, dir, "resource/tenant/resource.yaml", "Resource", "tenant", "resource: {apiVersion: example.com/v1, kind: Pod}")
	testutil.WriteView(t, dir, "resource/tenant/tenant.yaml", "example.com/v1", "Pod", "tenant", "columns: [{header: TENANT, path: .spec.tenant}]")
	testutil.WriteView(t, dir, "resource/pods/site.yaml", "v1", "Pod", "site", "columns: [{header: GENERIC, path: .site}]")
	testutil.WriteView(t, dir, "resource/pods.example.com/site.yaml", "example.com/v1", "Pod", "site", "columns: [{header: GROUP, path: .site}]")
	c, err := layoutCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	core := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	other := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Pod"}
	plan := queryPlan{Kinds: []schema.GroupVersionKind{core, other}, Visible: []bool{true, true},
		Mappings: map[schema.GroupVersionKind]*meta.RESTMapping{}}
	for _, kind := range plan.Kinds {
		gr := schema.GroupResource{Group: kind.Group, Resource: "pods"}
		plan.Mappings[kind] = &meta.RESTMapping{Resource: gr.WithVersion(kind.Version)}
		keys := orm.ResourceViewKeys(kind, gr)
		if kind == other {
			if _, err := c.table(keys, []string{"resources"}, kind); err == nil || !strings.Contains(err.Error(), "unknown layout") {
				t.Errorf("foreign kind inherited core resource view: %v", err)
			}
			if _, err := c.table(keys, []string{"extra"}, kind); err == nil {
				t.Error("foreign kind inherited core overlay")
			}
			got, err := c.table(keys, []string{"tenant", "site"}, kind)
			if err != nil || !slices.Contains(got.headers, "TENANT") || !slices.Contains(got.headers, "GROUP") {
				t.Errorf("lost foreign kind's views or its group-specific override: %+v, %v", got, err)
			}
		} else {
			got, err := c.table(keys, []string{"image", "extra", "resources", "site"}, kind)
			if err != nil || !slices.Contains(got.headers, "LOCALIMAGE") || !slices.Contains(got.headers, "EXTRA") ||
				!slices.Contains(got.headers, "CPU-REQ") || !slices.Contains(got.headers, "GENERIC") {
				t.Errorf("lost built-in, overlay or unbound views: %+v, %v", got, err)
			}
		}
	}
	views, err := c.queryViews(&plan, []string{"resources", "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range views[other].fields {
		if column.header != "TENANT" {
			t.Errorf("foreign query level inherited %q", column.header)
		}
	}
	for _, column := range views[core].fields {
		if column.header == "TENANT" {
			t.Error("core query level inherited tenant view")
		}
	}
	for _, alias := range []string{"pods.example.com", "Pod.v1.example.com"} {
		list, err := c.LayoutNames(alias)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(list, "tenant") {
			t.Errorf("view missing for %s", alias)
		}
		if slices.Contains(list, "env") {
			t.Errorf("offline %s lists core env", alias)
		}
	}
	for _, alias := range []string{"po", "pod", "pods"} {
		list, err := c.LayoutNames(alias)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(list, "env") {
			t.Errorf("inherited view missing for %s", alias)
		}
		if !slices.Contains(list, "extra") {
			t.Errorf("overlay view missing for %s", alias)
		}
		if slices.Contains(list, "tenant") {
			t.Errorf("offline %s lists tenant view", alias)
		}
	}
}

func TestFolderNameDoesNotBindItsResource(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "resource/pod/resource.yaml", "Resource", "pod", "resource: {apiVersion: example.com/v1, kind: Pod}")
	testutil.WriteView(t, dir, "resource/pod/foreign.yaml", "example.com/v1", "Pod", "foreign", "columns: [{header: NAME, path: .metadata.name}]")
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"pods": false, "Pod.v1.example.com": true} {
		names, err := c.LayoutNames(name)
		if err != nil || slices.Contains(names, "foreign") != want {
			t.Fatalf("views %s = %v, %v", name, names, err)
		}
	}
}

func TestRelationCatalogReservesResourceDefinition(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "resource/cache.example.com/resource.yaml", "Resource", "cache.example.com", "resource: {apiVersion: example.com/v1, kind: Cache}\n")
	testutil.WriteView(t, dir, "resource/cache.example.com/summary.yaml", "example.com/v1", "Cache", "summary", "columns: [{header: SIZE, path: .spec.size}]")
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	views := c.effectiveViews(schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Cache"})
	if _, exists := views["resource"]; exists {
		t.Fatal("a resource definition was listed as a view")
	}
	if _, exists := views["summary"]; !exists {
		t.Fatal("missing view alongside resource definition")
	}
	testutil.WriteManifest(t, dir, "resource/cache.example.com/resource.yaml", "Resource", "cache.example.com", "resource: {apiVersion: example.com/v1, kind: Cache}\nrelatioon: []\n")
	_, err = testCatalog(dir, true)
	if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), "resource/cache.example.com/resource.yaml") {
		t.Fatalf("expected a source-qualified validation error, got %v", err)
	}
}

func planTestMapper() *meta.DefaultRESTMapper {
	core := schema.GroupVersion{Version: "v1"}
	apps := schema.GroupVersion{Group: "apps", Version: "v1"}
	cert := schema.GroupVersion{Group: "cert-manager.io", Version: "v1"}
	custom := schema.GroupVersion{Group: "test.io", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{core, apps, cert, custom})
	for gv, kinds := range map[schema.GroupVersion][]string{
		core:   {"Pod", "Secret", "ConfigMap", "PersistentVolumeClaim"},
		apps:   {"StatefulSet", "ReplicaSet", "Deployment"},
		cert:   {"Certificate", "Issuer"},
		custom: {"Start", "Middle", "Alternate", "Finish"},
	} {
		for _, kind := range kinds {
			mapper.Add(gv.WithKind(kind), meta.RESTScopeNamespace)
		}
	}
	mapper.Add(cert.WithKind("ClusterIssuer"), meta.RESTScopeRoot)
	mapper.Add(core.WithKind("PersistentVolume"), meta.RESTScopeRoot)
	return mapper
}

func TestDirectedQueryPlans(t *testing.T) {
	c, err := testCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	mapper := planTestMapper()
	for _, tc := range []struct {
		query, anchor, route string
		visible              []bool
		bind                 int
	}{
		{"statefulsets->pods->secrets<-certificates.cert-manager.io", "Pod", "StatefulSet -> Pod -> Secret <- Certificate", []bool{true, true, true, true}, 1},
		{"statefulsets -> secrets", "Pod", "StatefulSet -> Pod -> Secret", []bool{true, false, true}, 1},
		{"statefulsets -> persistentvolumes", "Pod", "StatefulSet -> Pod -> PersistentVolumeClaim -> PersistentVolume", []bool{true, false, false, true}, 1},
		{"persistentvolumes <- statefulsets", "Pod", "PersistentVolume <- PersistentVolumeClaim <- Pod <- StatefulSet", []bool{true, false, false, true}, 2},
		{"persistentvolumes <- statefulsets -> pods", "Pod", "PersistentVolume <- PersistentVolumeClaim <- StatefulSet -> Pod", []bool{true, false, true, true}, 3},
		{"secrets", "Pod", "Pod -> Secret", []bool{false, true}, 0},
		{"statefulsets", "Pod", "Pod <- StatefulSet", []bool{false, true}, 0},
		{"pods <- deployments", "Pod", "Pod <- ReplicaSet <- Deployment", []bool{true, false, true}, 0},
		{"certificates -> clusterissuers", "Certificate", "Certificate -> ClusterIssuer", []bool{true, true}, 0},
		{"issuers <- certificates", "Certificate", "Issuer <- Certificate", []bool{true, true}, 1},
	} {
		t.Run(tc.query, func(t *testing.T) {
			anchor, err := mapper.KindFor(schema.GroupVersionResource{Resource: strings.ToLower(tc.anchor)})
			if err != nil {
				t.Fatal(err)
			}
			p, err := c.planQuery(mapper, anchor, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			path := p.Kinds[0].Kind
			for i, s := range p.Steps {
				arrow := " -> "
				if s.Reverse {
					arrow = " <- "
				}
				path += arrow + p.Kinds[i+1].Kind
			}
			if path != tc.route || !reflect.DeepEqual(p.Visible, tc.visible) || p.Anchor != tc.bind {
				t.Errorf("plan = %s, visible %v, bind %d; want %s, %v, %d", path, p.Visible, p.Anchor, tc.route, tc.visible, tc.bind)
			}
			for _, kind := range p.Kinds {
				if p.Mappings[kind] == nil {
					t.Errorf("missing validated mapping: %v", kind)
				}
			}
		})
	}
	pod := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	for _, query := range []string{"pods ->", "-> pods", "pods <- -> pods", "secrets -> pods", "unserved", "pods/service", "pods < stuff", "pods -> pods"} {
		if _, err := c.planQuery(mapper, pod, query); err == nil {
			t.Errorf("accepted invalid query %q", query)
		}
	}
}

func TestQueryPathAmbiguity(t *testing.T) {
	dir := t.TempDir()
	for _, item := range []struct {
		from string
		to   []string
	}{
		{"Start", []string{"Middle", "Alternate"}}, {"Middle", []string{"Finish"}}, {"Alternate", []string{"Finish"}},
		{"Finish", []string{"Start"}},
	} {
		var body strings.Builder
		body.WriteString("resource: {apiVersion: test.io/v1, kind: " + item.from + "}\nrelations:\n")
		for _, target := range item.to {
			body.WriteString("  - {id: to-" + target + ", via: nameRef, paths: [.spec.target], to: {apiVersion: test.io/v1, kind: " + target + "}}\n")
		}
		testutil.WriteManifest(t, dir, "resource/"+strings.ToLower(item.from)+"/resource.yaml", "Resource", strings.ToLower(item.from), body.String())
	}
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	start := schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Start"}
	if _, err = c.planQuery(planTestMapper(), start, "start -> finish"); err == nil || !strings.Contains(err.Error(), "Middle") || !strings.Contains(err.Error(), "Alternate") {
		t.Fatalf("missing alternatives in ambiguity diagnostic: %v", err)
	}
	if _, err = c.planQuery(planTestMapper(), start, "starts -> middles -> finish"); err != nil {
		t.Fatalf("explicit route: %v", err)
	}
	middle := start.GroupVersion().WithKind("Middle")
	plan, err := c.planQuery(planTestMapper(), middle, "start -> finish")
	if err != nil || len(plan.Kinds) != 3 || plan.Kinds[1] != middle || plan.Anchor != 1 || plan.Visible[1] {
		t.Fatalf("selected kind should disambiguate the two shortest paths: %+v, %v", plan, err)
	}
}

func TestHiddenSelectionAcrossSeveralArrows(t *testing.T) {
	gv := schema.GroupVersion{Group: "test.io", Version: "v1"}
	start, middle, alt, end := gv.WithKind("Start"), gv.WithKind("Middle"), gv.WithKind("Alternate"), gv.WithKind("Finish")
	c := &Catalog{Catalog: orm.Catalog{RelationsByKind: orm.RelationCatalog{
		start:  {{From: start, To: alt}, {From: start, To: middle}},
		middle: {{From: middle, To: alt}, {From: middle, To: end}},
		alt:    {{From: alt, To: middle}, {From: alt, To: end}},
	}}}
	expr := "start -> alternate -> finish"
	_, err := c.planQuery(planTestMapper(), middle, expr)
	if err == nil || !strings.Contains(err.Error(), "ambiguous position") || !strings.Contains(err.Error(), "Middle") {
		t.Fatalf("two equally short placements of the selection: %v", err)
	}
	// Now the usual second segment already passes through the selection.
	// Putting it in the first segment would lengthen the query and repeat it.
	c.RelationsByKind[alt] = []*orm.Association{{From: alt, To: middle}}
	p, err := c.planQuery(planTestMapper(), middle, expr)
	if err != nil || !slices.Equal(p.Kinds, []schema.GroupVersionKind{start, alt, middle, end}) ||
		p.Anchor != 2 || !slices.Equal(p.Visible, []bool{true, true, false, true}) {
		t.Fatalf("shortest placement in second segment: %+v, %v", p, err)
	}
}

func TestHiddenSelectionAvoidsCyclesAndExplicitOnlyEdges(t *testing.T) {
	gv := schema.GroupVersion{Group: "test.io", Version: "v1"}
	start, bridge, anchor, end := gv.WithKind("Start"), gv.WithKind("Bridge"), gv.WithKind("Selected"), gv.WithKind("Finish")
	one, two := gv.WithKind("First"), gv.WithKind("Second")
	detour := &orm.Association{From: start, To: one, ExplicitOnly: true}
	rels := orm.RelationCatalog{
		start:  {{From: start, To: end}, {From: start, To: bridge}, detour},
		bridge: {{From: bridge, To: anchor}, {From: bridge, To: end}},
		anchor: {{From: anchor, To: bridge}},
		one:    {{From: one, To: two}},
		two:    {{From: two, To: anchor}},
	}
	segment := querySegment{from: start, to: end, direction: orm.ForwardOnly}
	if paths := routesThrough(rels.Graph(), segment, anchor); len(paths) > 0 {
		t.Fatal("an inferred path repeated Bridge or used an explicit-only edge")
	}
	detour.ExplicitOnly = false
	paths := routesThrough(rels.Graph(), segment, anchor)
	name := func(k schema.GroupVersionKind) string { return k.Kind }
	if len(paths) != 1 || orm.QueryRouteLabel(start, paths[0], name) != "Start -> First -> Second -> Selected -> Bridge -> Finish" {
		t.Fatalf("expected the longer loop-free path through the selected kind: %v", paths)
	}
}

func TestQueryParallelRelationsShareOneStep(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "resource/pod/resource.yaml", "Resource", "pod", `resource: {apiVersion: v1, kind: Pod}
relations:
  - id: additional-secret
    via: nameRef
    path: .metadata.annotations.secret
    to: {apiVersion: v1, kind: Secret}`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	pod := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	for _, expression := range []string{"pods -> secrets", "secrets <- pods"} {
		p, err := c.planQuery(planTestMapper(), pod, expression)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		if len(p.Steps) == 1 {
			for _, edge := range p.Steps[0].Edge.Variants {
				ids = append(ids, edge.ID)
			}
		}
		if !slices.Contains(ids, "additional-secret") || !slices.Contains(ids, "secrets") {
			t.Fatalf("%q lost a relation: %+v", expression, p.Steps)
		}
	}
}

func TestQueryReadsScopedBindingsInBothDirections(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "resource/start/resource.yaml", "Resource", "start", `resource: {apiVersion: test.io/v1, kind: Start}
scopes:
  group: {paths: ['.spec.primary[*]', '.spec.secondary[*]']}
  member: {under: group, path: '.members[*]'}
relations:
  - id: settings
    via: nameRef
    from: member
    bind: {path: .settings, name: .name, key: .key, optional: .optional}
    to: {apiVersion: test.io/v1, kind: Finish}
`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	kind := schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Start"}
	source := jsonViewObject(t, `{"apiVersion":"test.io/v1","kind":"Start","metadata":{"name":"grouped"},"spec":{
	  "primary":[{"members":[{"settings":{"name":"shared","key":"with.dots"}},{"noRef":true}]}],
	  "secondary":[{"members":[{"settings":{"name":"shared","key":"other"}},{"settings":{"name":"second","key":{"malformed":"private-text"}}}]}]}}`)
	for _, expression := range []string{"starts -> finish", "finish <- starts"} {
		p, err := c.planQuery(planTestMapper(), kind, expression)
		if err != nil {
			t.Fatal(err)
		}
		edge := p.Steps[0].Edge
		refs, err := edge.References(source)
		if err != nil || !slices.Equal(refs, []orm.RelationTarget{{Name: "shared"}, {Name: "second"}}) {
			t.Fatalf("query %q returned %v, %v", expression, refs, err)
		}
		if edge.MetadataOnly {
			t.Fatal("scoped spec references require source objects")
		}
	}
	edge := c.RelationsByKind[kind][0]
	members, err := edge.Scope.AllMembers(source.Object)
	if err != nil || len(members) != 4 {
		t.Fatalf("expected 4 source rows, got %v, %v", len(members), err)
	}
	for i, member := range members {
		parent := "primary"
		if i >= 2 {
			parent = "secondary"
		}
		if len(member.Trail) != 2 || !slices.Equal(member.Trail[0].Path.Fields, []string{"spec", parent}) ||
			member.Trail[0].Index != 0 || member.Trail[1].Index != i%2 {
			t.Errorf("lost physical source row for member %d", i)
		}
	}
	bound, ok, err := edge.BindingAt(source.Object, members[0].Data, true)
	if err != nil || !ok || bound.Name != "shared" || !bound.Keyed || bound.Key != "with.dots" || bound.Optional {
		t.Fatalf("first row: %+v, %v, %v", bound, ok, err)
	}
	if _, ok, err := edge.BindingAt(source.Object, members[1].Data, true); err != nil || ok {
		t.Fatalf("missing binding matched: %v, %v", ok, err)
	}
	if _, _, err := edge.BindingAt(source.Object, members[3].Data, true); err == nil || strings.Contains(err.Error(), "private-text") {
		t.Fatalf("malformed binding diagnostic: %v", err)
	}
}

func TestScopeOverrideUpdatesInheritedRelations(t *testing.T) {
	base := `resource: {apiVersion: test.io/v1, kind: Start}
scopes:
  group: {path: '.spec.primary[*]'}
  member: {under: group, path: '.members[*]'}
relations:
  - id: selected
    via: nameRef
    from: member
    bind: {path: .ref, name: .id, optional: .mayBeMissing}
    to: {apiVersion: test.io/v1, kind: Finish}
  - id: root
    via: nameRef
    bind: {path: .metadata.labels, name: .selected}
    to: {apiVersion: test.io/v1, kind: Finish}
  - id: mixed
    via: nameRef
    bind: {path: '@', name: .metadata.name, key: .spec.key}
    to: {apiVersion: test.io/v1, kind: Finish}
`
	const override = "resource: {apiVersion: test.io/v1, kind: Start}\nscopes: {group: {path: '.metadata.ownerReferences[*]'}}"
	units, err := manifest.ReadFS(tableTestCatalog(), "unit", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	layers := []catalogLayer{units}
	for _, definition := range []string{base, override} {
		const path = "resource/start/resource.yaml"
		layer := fstest.MapFS{path: {Data: []byte(testutil.Manifest("Resource", "start", definition))}}
		docs, err := manifest.ReadFS(layer, ".", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		layers = append(layers, docs)
	}
	c, err := buildCatalog(layers, pluginconfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	kind := schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Start"}
	source := jsonViewObject(t, `{"apiVersion":"test.io/v1","kind":"Start","metadata":{"name":"one","labels":{"selected":"from-root"},
	  "ownerReferences":[{"members":[{"ref":{"id":"from-metadata","mayBeMissing":true}}]}]},
	  "spec":{"primary":[{"members":[{"ref":{"id":"old"}}]}]}}`)
	for _, edge := range c.RelationsByKind[kind] {
		if !edge.MetadataOnly || edge.BindingMetadataOnly() != (edge.ID != "mixed") {
			t.Errorf("invalid query or view metadata requirement for %s", edge.ID)
		}
		if edge.ID == "selected" && edge.Scope != c.Scopes[kind]["member"] {
			t.Fatal("inherited relation still uses its old scope")
		}
		refs, err := edge.References(source)
		name := map[string]string{"selected": "from-metadata", "root": "from-root", "mixed": "one"}[edge.ID]
		if err != nil || !slices.Equal(refs, []orm.RelationTarget{{Name: name}}) {
			t.Errorf("%s: %v, %v", edge.ID, refs, err)
		}
		if edge.ID == "selected" {
			members, err := edge.Scope.AllMembers(source.Object)
			if err != nil || len(members) != 1 {
				t.Fatalf("overridden scope returned %d members, %v", len(members), err)
			}
			ref, ok, err := edge.BindingAt(source.Object, members[0].Data, true)
			if err != nil || !ok || !ref.Optional || ref.Keyed {
				t.Errorf("optional unkeyed binding: %+v, %v, %v", ref, ok, err)
			}
			for _, data := range []any{
				map[string]any{"ref": map[string]any{"id": "value", "mayBeMissing": []any{"private-text"}}},
				map[string]any{"ref": map[string]any{"id": []any{"private-text"}}},
			} {
				if _, _, err := edge.BindingAt(source.Object, data, true); err == nil || strings.Contains(err.Error(), "private-text") {
					t.Errorf("invalid binding diagnostic: %v", err)
				}
			}
		}
	}
}

func TestInvalidScopedRelationDefinitions(t *testing.T) {
	const scopes = "scopes: {member: {path: '.spec.members[*]'}}\n"
	const edge = "relations:\n  - {id: settings, via: nameRef, to: {apiVersion: test.io/v1, kind: Finish}, "
	for _, tc := range []struct{ name, body string }{
		{"cycle", "scopes: {a: {under: b, path: '.items[*]'}, b: {under: a, path: '.items[*]'}}"},
		{"unknown parent", "scopes: {a: {under: b, path: '.items[*]'}}"},
		{"scope path is scalar", "scopes: {a: {path: .spec.items}}"},
		{"ambiguous scope paths", "scopes: {a: {path: '.one[*]', paths: ['.two[*]']}}"},
		{"unknown source", scopes + edge + "from: unknown, bind: {path: .ref, name: .name}}"},
		{"invalid binding field", scopes + edge + "bind: {path: .ref, name: '.name[*]'}}"},
		{"missing binding name", scopes + edge + "bind: {path: .ref}}"},
		{"path and binding", scopes + edge + "path: .spec.name, bind: {path: .ref, name: .name}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.WriteManifest(t, dir, "resource/start/resource.yaml", "Resource", "start", "resource: {apiVersion: test.io/v1, kind: Start}\n"+tc.body)
			if _, err := testCatalog(dir, true); err == nil || !strings.Contains(filepath.ToSlash(err.Error()), "start/resource.yaml") {
				t.Fatalf("invalid scoped relation definition: %v", err)
			}
		})
	}
}

func TestResourceCatalogInvalidDefinitions(t *testing.T) {
	const validTarget = "{apiVersion: v1, kind: Secret}"
	for _, tc := range []struct{ issue, definition string }{
		{"unknown via", "{id: bad, via: unknown, to: " + validTarget + "}"},
		{"no target", "{id: bad, via: controllerOwner}"},
		{"missing id", "{via: nameRef, path: .spec.name, to: " + validTarget + "}"},
		{"bad group", "{id: bad, via: nameRef, path: .spec.name, to: {apiVersion: BAD!/v1, kind: Secret}}"},
		{"invalid version", "{id: bad, via: nameRef, path: .spec.name, to: {apiVersion: /v1, kind: Secret}}"},
		{"paths mixed", "{id: bad, via: nameRef, path: .one, paths: [.two], to: " + validTarget + "}"},
		{"no field", "{id: bad, via: nameRef, to: " + validTarget + "}"},
		{"empty path", "{id: bad, via: nameRef, paths: ['  '], to: " + validTarget + "}"},
		{"syntax", "{id: bad, via: nameRef, path: '.spec[', to: " + validTarget + "}"},
		{"owner path", "{id: bad, via: controllerOwner, path: .one, to: " + validTarget + "}"},
		{"wrong defaults", "{id: bad, via: nameRef, path: .x, defaults: {kind: X}, to: " + validTarget + "}"},
		{"bad default group", "{id: bad, via: objectRef, path: .x, defaults: {group: 'wrong!'}, to: " + validTarget + "}"},
		{"object paths", "{id: bad, via: objectRef, paths: [.one,.two], to: " + validTarget + "}"},
		{"selects on nameRef", "{id: bad, via: nameRef, path: .ref, selects: {refKey: .section, collection: .members, memberKey: .name}, to: " + validTarget + "}"},
		{"selects missing member key", "{id: bad, via: objectRef, path: .ref, selects: {refKey: .section, collection: .members}, to: " + validTarget + "}"},
		{"selects collection wildcard", "{id: bad, via: objectRef, path: .ref, selects: {refKey: .section, collection: '.members[*]', memberKey: .name}, to: " + validTarget + "}"},
		{"mixed target", "{id: bad, via: objectRef, path: .spec.ref, to: {apiVersion: v1, kind: Secret, oneOf: [" + validTarget + "]}}"},
		{"empty oneOf", "{id: bad, via: objectRef, path: .spec.ref, to: {oneOf: []}}"},
		{"duplicate oneOf", "{id: bad, via: objectRef, path: .spec.ref, to: {oneOf: [" + validTarget + ", " + validTarget + "]}}"},
	} {
		t.Run(tc.issue, func(t *testing.T) {
			dir := t.TempDir()
			testutil.WriteManifest(t, dir, "resource/foo/resource.yaml", "Resource", "foo", "resource: {apiVersion: test.io/v1, kind: Foo}\nrelations:\n  - "+tc.definition)
			if _, err := testCatalog(dir, true); err == nil || !strings.Contains(filepath.ToSlash(err.Error()), "foo/resource.yaml") {
				t.Fatalf("expected invalid relation with location, got %v", err)
			}
		})
	}
}

func TestQueryAcceptsIrregularCustomKindName(t *testing.T) {
	gv := schema.GroupVersion{Group: "test.io", Version: "v1"}
	mapper := planTestMapper()
	mapper.AddSpecific(gv.WithKind("SupplyOrder"), gv.WithResource("requests"), gv.WithResource("request"), meta.RESTScopeNamespace)
	c := &Catalog{Catalog: orm.Catalog{RelationsByKind: orm.RelationCatalog{gv.WithKind("SupplyOrder"): nil}}}
	for _, name := range []string{"SupplyOrder", "SupplyOrder.test.io", "SupplyOrder.v1.test.io", "requests", "request"} {
		kind, err := c.ResolveQueryKind(mapper, name)
		if err != nil || kind != gv.WithKind("SupplyOrder") {
			t.Errorf("resolve %q = %v, %v", name, kind, err)
		}
	}
}

func TestRelationPathResolvesExactTargetWhenAPIResourceShadowsKind(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteView(t, dir, "resource/colorbooks/tone.yaml", "example.com/v1", "ColorBook", "tone", "columns: [{header: TONE, path: .metadata.name}]")
	testutil.WriteManifest(t, dir, "resource/widget/resource.yaml", "Resource", "widget", `resource: {apiVersion: example.com/v1, kind: Widget}
relations:
  - {id: colors, via: nameRef, path: .spec.colors, to: {apiVersion: example.com/v1, kind: ColorBook}}
`)
	c, err := testCatalog(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	path, err := c.RelationPath("widget", "colorbook")
	if err != nil {
		t.Fatal(err)
	}
	gv := schema.GroupVersion{Group: "example.com", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	mapper.Add(gv.WithKind("Widget"), meta.RESTScopeNamespace)
	mapper.AddSpecific(gv.WithKind("Other"), gv.WithResource("colorbook"), gv.WithResource("other"), meta.RESTScopeNamespace)
	if _, err := c.planQuery(mapper, gv.WithKind("Widget"), path.Query); err == nil || !strings.Contains(err.Error(), "ColorBook") {
		t.Fatalf("missing exact target should be identified: %v", err)
	}
	mapper.AddSpecific(gv.WithKind("ColorBook"), gv.WithResource("palettes"), gv.WithResource("palette"), meta.RESTScopeNamespace)
	plan, err := c.planQuery(mapper, gv.WithKind("Widget"), path.Query)
	if err != nil || !slices.Equal(plan.Kinds, []schema.GroupVersionKind{gv.WithKind("Widget"), gv.WithKind("ColorBook")}) {
		t.Fatalf("copied path %q selected a different API kind: %v, %v", path.Query, plan, err)
	}
	target := path.Levels[1]
	if !slices.Contains(c.LayoutNamesForKind(target.Kind), "tone") {
		t.Fatal("target view missing from the offline path")
	}
	views, err := c.queryViews(plan, []string{target.Resource + "/tone"})
	if err != nil || views[target.Kind] == nil || len(views[target.Kind].fields) == 0 {
		t.Fatalf("selecting the displayed target/view failed: %v", err)
	}
	gvrKind, err := c.ResolveQueryKind(mapper, "colorbook.v1.example.com")
	if err != nil || gvrKind != gv.WithKind("Other") {
		t.Fatalf("lowercase API resource should still use discovery: %v, %v", gvrKind, err)
	}
}

func TestRelationPathsPreserveNativeAPIGroupAndVersion(t *testing.T) {
	core := schema.GroupVersion{Version: "v1"}
	events := schema.GroupVersion{Group: "events.k8s.io", Version: "v1"}
	scalingV1 := schema.GroupVersion{Group: "autoscaling", Version: "v1"}
	scalingV2 := schema.GroupVersion{Group: "autoscaling", Version: "v2"}
	from := core.WithKind("Pod")
	targets := []schema.GroupVersionKind{events.WithKind("Event"), scalingV1.WithKind("HorizontalPodAutoscaler")}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{core, events, scalingV2, scalingV1})
	for _, kind := range append(slices.Clone(targets), from, core.WithKind("Event"), scalingV2.WithKind("HorizontalPodAutoscaler")) {
		mapper.Add(kind, meta.RESTScopeNamespace)
	}
	for _, target := range targets {
		t.Run(target.Kind, func(t *testing.T) {
			c := &Catalog{Catalog: orm.Catalog{RelationsByKind: orm.RelationCatalog{from: {{From: from, To: target, ID: "related"}}}}}
			if err := c.RegisterDefinition(from, orm.ResourceSpec{}); err != nil {
				t.Fatal(err)
			}
			path, err := c.RelationPath("po", target.Kind)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := c.planQuery(mapper, from, path.Query)
			if err != nil || plan.Kinds[1] != target {
				t.Fatalf("copied path %q did not select %s: %v, %v", path.Query, target, plan, err)
			}
		})
	}
}
