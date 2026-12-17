package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krizi/kubectl-orm/internal/testutil"
)

func TestORMInspectionCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", dir)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "unavailable"))
	testutil.WriteManifest(t, dir, "ticket.yaml", "Resource", "ticket", `entity:
  name: WorkTicket
  source: {apiVersion: example.org/v1, kind: Ticket}
  properties:
    score: {type: integer, path: .spec.score, required: true}
    nodeName: {type: string, path: .spec.node}
  associations:
    - name: assignedNode
      many-to-one: {entity: Node}
      inverse: tickets
      join: {via: nameRef, property: nodeName}`)
	list := hierarchyCLI(t, "", "entities", "--offline")
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(list), "\n")[1:] {
		names = append(names, strings.Fields(line)[0])
	}
	if !slices.IsSorted(names) || !slices.Contains(names, "WorkTicket") || !slices.Contains(names, "Container") || !slices.Contains(names, "Pod") {
		t.Fatal(list)
	}
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"Container", []string{"virtual/v1/Container", "parentId, name", "image string .image", "ports[].number integer .containerPort", "resources.requests map", "pod Pod many-to-one", "deploymentTemplate Deployment many-to-one"}},
		{"Pod", []string{"serviceAccount ServiceAccount many-to-one", "envSecret Secret many-to-many"}},
		{"WorkTicket", []string{"example.org/v1/Ticket", "score integer .spec.score required", "assignedNode Node many-to-one nameRef"}},
		{"v1/Node", []string{"tickets WorkTicket one-to-many nameRef"}},
	} {
		got := strings.Join(strings.Fields(hierarchyCLI(t, "", "describe", tc.name)), " ")
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("describe %s lacks %q:\n%s", tc.name, w, got)
			}
		}
	}
	plan := hierarchyCLI(t, "", "explain", "FROM Pod p JOIN p.node n")
	for _, w := range []string{"FROM Pod AS p", "JOIN p.node -> v1/Node AS n (many-to-one, nameRef)", "OUTPUT tree", "SQLite query plan", "SCAN"} {
		if !strings.Contains(plan, w) {
			t.Fatal(plan)
		}
	}
	query := "FROM views.pod-placement"
	if got := hierarchyCLI(t, "", "explain", query, "--flat"); !strings.Contains(got, "VIEW pod-placement") || !strings.Contains(got, "p.candidateNodes") || !strings.Contains(got, "OUTPUT rows") {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"describe", "MissingEntity"}, {"explain", "FROM Pod p JOIN Node n"}, {"explain", "SELECT nonsense FROM Pod p"}} {
		if code, _, _ := runCLI("", args...); code == 0 {
			t.Errorf("accepted %q", args)
		}
	}
	invalid := "apiVersion: example.org/v1\nkind: Ticket\nmetadata: {name: broken}\nspec: {score: many}\n"
	if got := hierarchyCLI(t, invalid, "explain", "FROM WorkTicket w JOIN w.assignedNode n", "-f", "-"); !strings.Contains(got, "assignedNode") {
		t.Fatal(got)
	}
	if code, _, _ := runCLI(invalid, "query", "FROM WorkTicket", "-f", "-"); code == 0 {
		t.Fatal("query unexpectedly accepted a non-integer mapped field")
	}
	const custom = "apiVersion: local.test/v1\nkind: UnmappedType\nmetadata: {name: one}\n"
	if got := hierarchyCLI(t, custom, "describe", "UnmappedType", "-f", "-"); !strings.Contains(got, "local.test/v1/UnmappedType") {
		t.Fatal(got)
	}
}

func TestORMDiscoverTypesWithoutFetchingInstances(t *testing.T) {
	api := newAPIFixture(t)
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	for _, args := range [][]string{{"entities"}, {"describe", "Widget"}, {"explain", "FROM Widget"}} {
		got := hierarchyCLI(t, "", append(args, "--discover")...)
		if !strings.Contains(got, "Widget") {
			t.Fatalf("%v: %s", args, got)
		}
	}
	if api.requested("/namespaces/") || api.requested("/widgets") || api.requested("/pods") {
		t.Fatalf("metadata fetched instances: %v", api.requests)
	}
}

func TestORMBarePropertiesAndShell(t *testing.T) {
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "unavailable"))
	input := `apiVersion: v1
kind: List
items:
- {apiVersion: v1, kind: Pod, metadata: {name: busy}, status: {phase: Running}}
- {apiVersion: v1, kind: Pod, metadata: {name: waiting}, status: {phase: Pending}}
`
	for _, tc := range []struct{ q, want string }{
		{"FROM Pod WHERE phase != 'Running'", "Pod Pod/default/waiting"},
		{"SELECT phase, count(*) AS n FROM Pod GROUP BY phase ORDER BY n, phase", "phase n Pending 1 Running 1"},
		{"SELECT lower(phase) AS phase FROM Pod ORDER BY phase", "phase pending running"},
		{"SELECT DISTINCT phase FROM Pod ORDER BY phase", "phase Pending Running"},
		{"SELECT phase status FROM Pod p WHERE p.name='waiting'", "status Pending"},
	} {
		got := hierarchyCLI(t, input, "query", tc.q, "-f", "-")
		if strings.Join(strings.Fields(got), " ") != tc.want {
			t.Fatalf("%s:\n%s", tc.q, got)
		}
	}
	const fixture = "testdata/virtual.yaml"
	containers := hierarchyCLI(t, "", "query", "FROM Container", "-f", fixture)
	if !strings.Contains(containers, "Pod/demo/web") || !strings.Contains(containers, "Container/demo/setup") {
		t.Fatal(containers)
	}
	shell := hierarchyCLI(t, "help\ndescribe Container\nexplain \"FROM Pod p JOIN p.node n\"\nFROM Container;\nSELECT name,image \\\nFROM Container ORDER BY name;\nview\nexit\nFROM Unknown\n", "shell", "--offline", "-f", fixture)
	for _, w := range []string{containers, "image", "pod", "SQLite query plan", "setup:2", "pod-placement"} {
		if !strings.Contains(shell, w) {
			t.Fatalf("shell lacks %q:\n%s", w, shell)
		}
	}
	if strings.Contains(shell, "orm>") {
		t.Fatal("unexpected prompt on piped input")
	}
	code, out, diag := runCLI("not-a-command\nFROM Container", "shell", "-f", fixture)
	if code == 0 || !strings.Contains(diag, "unknown shell command") || out != containers {
		t.Fatalf("%d %s%s", code, out, diag)
	}
}

type ormTestWriter func([]byte) (int, error)

func (f ormTestWriter) Write(p []byte) (int, error) { return f(p) }

func TestORMWatchRefreshesJoinedLiveObjects(t *testing.T) {
	var nodeLists atomic.Int32
	api := newAPIFixtureWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","kind":"Pod","namespaced":true,"verbs":["get","list"]},{"name":"nodes","kind":"Node","verbs":["get","list"]}]}`)
		case "/api/v1/namespaces/demo/pods":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"demo"},"spec":{"nodeName":"worker"}}]}`)
		case "/api/v1/nodes/worker":
			zone := "west"
			if nodeLists.Add(1) >= 3 {
				zone = "east"
			}
			fmt.Fprintf(w, `{"apiVersion":"v1","kind":"Node","metadata":{"name":"worker","labels":{"zone":%q}}}`, zone)
		default:
			serveFixtureObjects(w, r)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var frames []string
	writer := ormTestWriter(func(p []byte) (int, error) {
		frames = append(frames, string(p))
		if strings.Contains(string(p), "east") {
			cancel()
		}
		return len(p), nil
	})
	var diag strings.Builder
	code := execute(ctx, []string{"watch", "SELECT n.metadata.labels.zone AS zone FROM Pod p JOIN p.node n", "--flat", "--interval", "5ms"}, strings.NewReader(""), writer, &diag)
	if code != 0 || diag.Len() != 0 || nodeLists.Load() < 3 || len(frames) != 2 || !strings.Contains(frames[0], "west") || !strings.Contains(frames[1], "east") {
		t.Fatalf("watch %d, frames %q, reads %v: %s", code, frames, api.requests, diag.String())
	}
}

func TestORMWatchManifestTransitions(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "unavailable"))
	t.Setenv("KUBECTL_ORM_VIEWS_DIR", t.TempDir())
	const pending = "apiVersion: v1\nkind: Pod\nmetadata: {name: waiting}\nstatus: {phase: Pending}\n"
	file := testutil.WriteFile(t, t.TempDir(), "pod.yaml", pending)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var frames []string
	writer := ormTestWriter(func(p []byte) (int, error) {
		frames = append(frames, string(p))
		switch len(frames) {
		case 1:
			if err := os.WriteFile(file, []byte("apiVersion: [unfinished"), 0600); err != nil {
				return 0, err
			}
		case 2:
			if err := os.WriteFile(file, []byte(strings.Replace(pending, "waiting", "other", 1)), 0600); err != nil {
				return 0, err
			}
		case 3:
			cancel()
		}
		return len(p), nil
	})
	var diag strings.Builder
	repair := ormTestWriter(func(p []byte) (int, error) {
		diag.Write(p)
		if err := os.WriteFile(file, []byte("apiVersion: v1\nkind: List\nitems: []\n"), 0600); err != nil {
			return 0, err
		}
		return len(p), nil
	})
	code := execute(ctx, []string{"watch", "FROM Pod WHERE phase != 'Running'", "--interval", "5ms", "-f", file}, strings.NewReader(""), writer, repair)
	if code != 0 || strings.Count(diag.String(), "(retrying)") != 1 || len(frames) != 3 || !strings.Contains(frames[0], "Pod/default/waiting") || strings.TrimSpace(frames[1]) != "Pod" || !strings.Contains(frames[2], "Pod/default/other") {
		t.Fatalf("%d %q %s", code, frames, diag.String())
	}
	for _, args := range [][]string{{"watch", "FROM Pod", "--interval", "0s"}, {"shell", "-f", "-"}, {"watch", "FROM Pod", "-f", "-"}} {
		if code, _, _ := runCLI("", args...); code == 0 {
			t.Fatalf("accepted %v", args)
		}
	}
}

type ormShellInput struct {
	*io.PipeReader
	waiting chan struct{}
	reads   int
}

func (r *ormShellInput) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 2 {
		close(r.waiting)
	}
	return r.PipeReader.Read(p)
}

func TestORMShellStopsWhileWaitingForInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pipe, feed := io.Pipe()
	defer pipe.Close()
	defer feed.Close()
	in := &ormShellInput{PipeReader: pipe, waiting: make(chan struct{})}
	go func() {
		if _, err := io.WriteString(feed, "help\n"); err != nil {
			return
		}
		select {
		case <-in.waiting:
			cancel()
		case <-ctx.Done():
		}
	}()
	var out, diag strings.Builder
	code := execute(ctx, []string{"shell"}, in, &out, &diag)
	if code != 0 || ctx.Err() != context.Canceled || !strings.Contains(out.String(), "describe ENTITY") || diag.Len() != 0 {
		t.Fatalf("%d %s%s", code, out.String(), diag.String())
	}
}
