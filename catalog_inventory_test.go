package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// One record per GroupResource. The version ordering comes from upstream discovery.
type releaseResource struct {
	group, kind, plural, scope, versions, shortNames, subresources string
}

func kubernetes137Inventory(t *testing.T) map[string]releaseResource {
	t.Helper()
	return readInventory(t, "kubernetes-v1.37.0.tsv")
}

func readInventory(t *testing.T, name string) map[string]releaseResource {
	t.Helper()
	file, err := os.Open(filepath.Join("internal", "orm", "inventory", name))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	rows := make(map[string]releaseResource)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 7 {
			t.Fatalf("invalid discovery inventory row %q", line)
		}
		r := releaseResource{fields[0], fields[1], fields[2], fields[3], fields[4], fields[5], fields[6]}
		key := r.group + "/" + r.plural
		if _, ok := rows[key]; ok {
			t.Fatalf("duplicate inventory resource %s", key)
		}
		rows[key] = r
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestBundledResourceInventory(t *testing.T) {
	want := make(map[schema.GroupKind]releaseResource)
	for _, filename := range []string{"kubernetes-v1.37.0.tsv", "extensions.tsv"} {
		for _, entry := range readInventory(t, filename) {
			if entry.scope == "Parent" {
				continue // Virtual projections have no Kubernetes discovery record.
			}
			group := entry.group
			if group == "core" {
				group = ""
			}
			want[schema.GroupKind{Group: group, Kind: entry.kind}] = entry
		}
	}
	type target struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
	}
	docs, err := manifest.ReadFS(bundledViews, ".", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	entities := map[string]target{}
	for _, doc := range docs {
		if doc.Kind != manifest.Resource {
			continue
		}
		var def struct {
			Entity struct {
				Name   string
				Source target
			}
		}
		if err := yaml.Unmarshal(doc.Spec, &def); err != nil {
			t.Fatal(err)
		}
		if def.Entity.Name == "" || entities[def.Entity.Name].Kind != "" {
			t.Fatalf("%s: missing or duplicate entity %q", doc.Path, def.Entity.Name)
		}
		entities[def.Entity.Name] = def.Entity.Source
	}
	type destination struct {
		target `yaml:",inline"`
		Entity string
		OneOf  []target `yaml:"oneOf"`
		Any    bool
	}
	type join struct {
		Via, Path    string
		ExplicitOnly bool `yaml:"explicitOnly"`
	}
	type association struct {
		Name       string
		OneToOne   *destination `yaml:"one-to-one"`
		OneToMany  *destination `yaml:"one-to-many"`
		ManyToOne  *destination `yaml:"many-to-one"`
		ManyToMany *destination `yaml:"many-to-many"`
		Join       join
	}
	known := map[schema.GroupVersionKind]bool{}
	namedTargets := map[schema.GroupVersionKind]string{}
	check := func(name string, data []byte) error {
		var doc struct {
			Entity struct {
				Resource     target `yaml:"source"`
				ID           []string
				Virtual      *yaml.Node
				Versions     []string
				Associations []association
			}
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		spec := doc.Entity
		if len(spec.ID) == 0 {
			return fmt.Errorf("%s: missing entity id", name)
		}
		gv, err := schema.ParseGroupVersion(spec.Resource.APIVersion)
		if err != nil || spec.Resource.APIVersion == "" || spec.Resource.Kind == "" {
			return fmt.Errorf("invalid API identity in %s", name)
		}
		versions := append([]string{gv.Version}, spec.Versions...)
		for _, version := range versions {
			gvk := schema.GroupVersion{Group: gv.Group, Version: version}.WithKind(spec.Resource.Kind)
			if known[gvk] {
				t.Errorf("duplicate catalog kind %s", gvk)
			}
			known[gvk] = true
		}
		key := gv.WithKind(spec.Resource.Kind).GroupKind()
		expected, builtin := want[key]
		if spec.Virtual == nil {
			if !builtin || expected.versions != strings.Join(versions, ",") {
				t.Errorf("%s: catalog versions %v, discovery %+v", name, versions, expected)
			}
			delete(want, key)
		}
		namespaceEdge := false
		for _, assoc := range spec.Associations {
			id := assoc.Name
			var to *destination
			for _, tgt := range []*destination{assoc.OneToOne, assoc.OneToMany, assoc.ManyToOne, assoc.ManyToMany} {
				if tgt != nil {
					if to != nil {
						return fmt.Errorf("%s.%s: multiple cardinalities", name, id)
					}
					to = tgt
				}
			}
			if to == nil {
				return fmt.Errorf("%s.%s: missing cardinality", name, id)
			}
			if to.Entity != "" {
				var ok bool
				if to.target, ok = entities[to.Entity]; !ok {
					return fmt.Errorf("%s.%s: unknown target entity %s", name, id, to.Entity)
				}
			}
			rel := assoc.Join
			if id == "namespace" {
				namespaceEdge = rel.Via == "nameRef" && rel.Path == ".metadata.namespace" && rel.ExplicitOnly && to.Kind == "Namespace" && to.APIVersion == "v1"
			}
			if to.Any {
				if rel.Via != "objectRef" || !rel.ExplicitOnly {
					t.Errorf("%s/%s: dynamic references must be explicit object references", name, id)
				}
				continue
			}
			targets := to.OneOf
			if len(targets) == 0 {
				targets = []target{to.target}
			}
			for _, to := range targets {
				gv, err := schema.ParseGroupVersion(to.APIVersion)
				if err != nil {
					return err
				}
				namedTargets[gv.WithKind(to.Kind)] = name + "/" + id
			}
		}
		if builtin && namespaceEdge != (expected.scope == "Namespaced") {
			t.Errorf("%s: namespace relation does not match %s scope", name, expected.scope)
		}
		return nil
	}
	for _, doc := range docs {
		if doc.Kind == manifest.Resource {
			if err := check(doc.Path, doc.Spec); err != nil {
				t.Fatal(err)
			}
		}
	}
	for key := range want {
		t.Errorf("missing built-in resource %s", key)
	}
	for kind, source := range namedTargets {
		if !known[kind] {
			t.Errorf("%s references undeclared kind %s", source, kind)
		}
	}
}

// Optionally compare the compact CI fixture against the release documents from
// kubernetes/kubernetes. Their paths and checksums are recorded in the fixture.
func TestKubernetes137Discovery(t *testing.T) {
	dir := os.Getenv("KUBECTL_ORM_DISCOVERY_DIR")
	if dir == "" {
		t.Skip("set KUBECTL_ORM_DISCOVERY_DIR to the upstream v1.37.0 api/discovery directory")
	}
	read := func(name, digest string, dst any) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != digest {
			t.Fatalf("%s: expected upstream SHA256 %s, got %s", name, digest, got)
		}
		if err := json.Unmarshal(data, dst); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]releaseResource{}
	add := func(group, version, kind, plural, scope string, verbs, aliases, subresources []string) {
		if strings.Contains(plural, "/") || !slices.Contains(verbs, "get") && !slices.Contains(verbs, "list") {
			return
		}
		key := group + "/" + plural
		names := strings.Join(aliases, ",")
		if names == "" {
			names = "-"
		}
		slices.Sort(subresources)
		subs := strings.Join(subresources, ",")
		if subs == "" {
			subs = "-"
		}
		row := releaseResource{group, kind, plural, scope, version, names, subs}
		if previous, ok := got[key]; ok {
			if row.kind != previous.kind || row.scope != previous.scope || row.shortNames != previous.shortNames || row.subresources != previous.subresources {
				t.Fatalf("inconsistent metadata for %s in versions %s and %s", key, previous.versions, version)
			}
			row.versions = previous.versions + "," + version
		}
		got[key] = row
	}
	var core metav1.APIResourceList
	read("api__v1.json", "42826c23c911b595c495f93ccfae15de0869908fa7d539601e4b3acbb8ebfffc", &core)
	subresources := make(map[string][]string)
	for _, r := range core.APIResources {
		if resource, sub, ok := strings.Cut(r.Name, "/"); ok {
			subresources[resource] = append(subresources[resource], sub)
		}
	}
	for _, r := range core.APIResources {
		scope := "Cluster"
		if r.Namespaced {
			scope = "Namespaced"
		}
		add("core", core.GroupVersion, r.Kind, r.Name, scope, r.Verbs, r.ShortNames, subresources[r.Name])
	}
	var grouped struct {
		Items []struct {
			Metadata metav1.ObjectMeta
			Versions []struct {
				Version   string
				Resources []struct {
					Resource, Scope   string
					ResponseKind      metav1.GroupVersionKind
					Verbs, ShortNames []string
					Subresources      []struct {
						Subresource string
					}
				}
			}
		}
	}
	read("aggregated_v2.json", "88bbc6838fa03ad402caf2796f59a03111865a31ec7216434b35e84b07fec5a8", &grouped)
	for _, group := range grouped.Items {
		for _, version := range group.Versions {
			for _, resource := range version.Resources {
				var subs []string
				for _, sub := range resource.Subresources {
					subs = append(subs, sub.Subresource)
				}
				add(group.Metadata.Name, version.Version, resource.ResponseKind.Kind, resource.Resource, resource.Scope, resource.Verbs, resource.ShortNames, subs)
			}
		}
	}
	want := kubernetes137Inventory(t)
	for key, expected := range want {
		if actual, ok := got[key]; !ok || actual != expected {
			t.Errorf("%s: fixture %+v, upstream discovery %+v", key, expected, actual)
		}
		delete(got, key)
	}
	for key := range got {
		t.Errorf("upstream resource missing from fixture: %s", key)
	}
}
