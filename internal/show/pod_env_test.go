package show

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/orm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type envFixture map[string]*unstructured.Unstructured

func (s envFixture) Get(_ context.Context, kind schema.GroupVersionKind, ns, name string, full bool) (*unstructured.Unstructured, error) {
	if !full || ns != "demo" {
		return nil, errors.New("unexpected scope or metadata request")
	}
	if name == "forbidden" {
		return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, name, errors.New("denied"))
	}
	obj := s[kind.Kind+"/"+name]
	if obj == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: kind.Kind}, name)
	}
	return obj, nil
}

func TestPodEnvDisplaysValuesOnOwningContainer(t *testing.T) {
	pod := jsonViewObject(t, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"demo","labels":{"example.org/tier":"local"}},"spec":{
	  "containers":[{"name":"app","resources":{"requests":{"cpu":"4m"}},"envFrom":[{"prefix":"APP_","configMapRef":{"name":"cfg"}},{"prefix":"APP_","secretRef":{"name":"auth"}},{"prefix":"APP_","configMapRef":{"name":"last"}}],
	    "env":[{"name":"APP_LEVEL","value":"explicit"},{"name":"USER","valueFrom":{"secretKeyRef":{"name":"auth","key":"ID"}}},
	    {"name":"BLANK","valueFrom":{"configMapKeyRef":{"name":"cfg","key":"EMPTY"}}},{"name":"OPTIONAL","valueFrom":{"secretKeyRef":{"name":"missing","key":"x","optional":true}}},
	    {"name":"APP_KEEP","valueFrom":{"configMapKeyRef":{"name":"cfg","key":"absent","optional":true}}},
	    {"name":"POD","valueFrom":{"fieldRef":{"fieldPath":"metadata.name"}}},{"name":"TIER","valueFrom":{"fieldRef":{"fieldPath":"metadata.labels['example.org/tier']"}}},
	    {"name":"RUNTIME","valueFrom":{"fieldRef":{"fieldPath":"status.podIP"}}},{"name":"MEM","valueFrom":{"resourceFieldRef":{"resource":"limits.memory"}}},{"name":"IMPLICIT_EMPTY"}]}],
	  "initContainers":[{"name":"init","env":[{"name":"LOG","valueFrom":{"configMapKeyRef":{"name":"cfg","key":"LEVEL"}}},{"name":"USER","valueFrom":{"secretKeyRef":{"name":"auth","key":"nested.key"}}}]}],
	  "ephemeralContainers":[{"name":"debug","env":[{"name":"DEBUG","value":"on"}]}]}}`)
	original := pod.DeepCopy()
	src := envFixture{
		"ConfigMap/cfg":  jsonViewObject(t, `{"apiVersion":"v1","kind":"ConfigMap","data":{"KEEP":"old","EMPTY":"","LEVEL":"info"}}`),
		"ConfigMap/last": jsonViewObject(t, `{"apiVersion":"v1","kind":"ConfigMap","data":{"ID":"last"}}`),
		"Secret/auth":    jsonViewObject(t, `{"apiVersion":"v1","kind":"Secret","data":{"ID":"YWxpY2U=","nested.key":"aW5pdA==","KEEP":"bmV3","LEVEL":"b2xk"}}`),
	}
	c, err := layoutCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"pod"}, []string{"resources", "env"})
	if err != nil {
		t.Fatal(err)
	}
	root, err := v.renderNode(context.Background(), pod, "", src)
	if err != nil {
		t.Fatal(err)
	}
	rows := plainTreeRows(root)
	if !reflect.DeepEqual(pod, original) {
		t.Fatal("env view modified the input Pod")
	}
	values := map[string]string{
		"app/APP_LEVEL": "literal=explicit", "app/APP_KEEP": "Secret/auth#KEEP=new", "app/APP_ID": "ConfigMap/last#ID=last", "app/APP_EMPTY": "ConfigMap/cfg#EMPTY=",
		"app/APP_nested.key": "Secret/auth#nested.key=init", "app/USER": "Secret/auth#ID=alice", "app/BLANK": "ConfigMap/cfg#EMPTY=",
		"app/POD": "fieldRef/metadata.name=web", "app/TIER": "fieldRef/metadata.labels['example.org/tier']=local", "app/RUNTIME": "fieldRef/status.podIP=<runtime>",
		"app/MEM": "resourceFieldRef/limits.memory=<runtime>", "app/IMPLICIT_EMPTY": "literal=", "init/LOG": "ConfigMap/cfg#LEVEL=info",
		"init/USER": "Secret/auth#nested.key=init", "debug/DEBUG": "literal=on",
	}
	container := ""
	var imported []string
	for _, row := range rows {
		label := row[nameColumn]
		switch {
		case strings.HasSuffix(label, "Container app"):
			container = "app"
			if row[4] != "4 mCPU" {
				t.Fatalf("missing resource value: %v", row)
			}
		case strings.HasSuffix(label, "Init container init"):
			container = "init"
		case strings.HasSuffix(label, "Ephemeral container debug"):
			container = "debug"
		case strings.Contains(label, "Env "):
			_, name, _ := strings.Cut(label, "Env ")
			key := container + "/" + name
			if container == "app" && strings.HasPrefix(name, "APP_") {
				imported = append(imported, name)
			}
			want, ok := values[key]
			if got := row[6] + "=" + row[7]; !ok || got != want {
				t.Errorf("%s: %q want %q", key, got, want)
			}
			delete(values, key)
		}
	}
	if len(values) != 0 {
		t.Fatalf("missing env rows %v; got %v", values, rows)
	}
	wantOrder := []string{"APP_EMPTY", "APP_KEEP", "APP_LEVEL", "APP_ID", "APP_nested.key"}
	if !slices.Equal(imported, wantOrder) {
		t.Errorf("import order %v, want %v", imported, wantOrder)
	}
}

func TestPodEnvReferenceFailures(t *testing.T) {
	c, err := layoutCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"pod"}, []string{"env"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, data, optional, diagnostic string }{
		{"forbidden", "", "true", "denied"}, {"missing", "", "false", "missing"}, {"empty", `"other":"unexpected-content"`, "false", "KEY"}, {"invalid", `"KEY":"unexpected-content"`, "true", "base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := jsonViewObject(t, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"demo"},"spec":{"containers":[{"name":"app","env":[{"name":"X","valueFrom":{"secretKeyRef":{"name":"`+tc.name+`","key":"KEY","optional":`+tc.optional+`}}}]}]}}`)
			src := envFixture{}
			if tc.data != "" {
				src["Secret/"+tc.name] = jsonViewObject(t, `{"apiVersion":"v1","kind":"Secret","data":{`+tc.data+`}}`)
			}
			_, err := v.renderNode(context.Background(), pod, "", src)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), "unexpected-content") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestPodEnvReferenceDiagnosticQuotesControlCharacters(t *testing.T) {
	c, err := layoutCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.table([]string{"pod"}, []string{"env"})
	if err != nil {
		t.Fatal(err)
	}
	pod := jsonViewObject(t, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"demo"},"spec":{"containers":[{"name":"app","env":[{"name":"X","valueFrom":{"secretKeyRef":{"name":"bad\nref","key":"KEY"}}}]}]}}`)
	for _, reader := range []orm.ObjectGetter{nil, envFixture{}} {
		_, err := v.renderNode(context.Background(), pod, "", reader)
		if err == nil || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), `bad\nref`) {
			t.Errorf("unsafe relation diagnostic: %q", err)
		}
	}
	remote := errors.New("server line one\nserver line two")
	_, err = v.renderNode(context.Background(), pod, "", failingEnvGetter{remote})
	if !errors.Is(err, remote) || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), `one\nserver`) {
		t.Errorf("expected one line while preserving API error: %q", err)
	}
}

type failingEnvGetter struct{ cause error }

func (f failingEnvGetter) Get(context.Context, schema.GroupVersionKind, string, string, bool) (*unstructured.Unstructured, error) {
	return nil, f.cause
}
