package show

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/krizi/kubectl-orm/internal/orm"
	"github.com/krizi/kubectl-orm/internal/ormquery"
	"github.com/krizi/kubectl-orm/internal/testutil"
	"golang.org/x/term"
)

func TestBundledORMRelationNamesAreIdentifiers(t *testing.T) {
	c, err := testCatalog("", false)
	if err != nil {
		t.Fatal(err)
	}
	graph := c.schemaSnapshot().Associations()
	for kind := range graph {
		for _, step := range graph.NamedSteps(kind) {
			if name := step.Name(); !orm.IsIdentifier(name) || ormquery.Clause(name) {
				t.Errorf("%s.%s needs quoting", kind.Kind, name)
			}
		}
	}
}

func TestORMShellCompletion(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteManifest(t, dir, "ticket.yaml", "Resource", "ticket", `entity:
  name: WorkTicket
  source: {apiVersion: example.org/v1, kind: Ticket}
  properties:
    nodeName: {type: string, path: .spec.node}
  associations:
    - name: assignedWorker
      many-to-one: {entity: Node}
      inverse: assignedTickets
      join: {via: nameRef, property: nodeName}`)
	c, err := testCatalog(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	file := testutil.WriteFile(t, t.TempDir(), "input.yaml", `apiVersion: v1
kind: List
items:
- {apiVersion: example.org/v1, kind: MyWidget, metadata: {name: first}}
- {apiVersion: other.example/v1, kind: MyWidget, metadata: {name: second}}
`)
	o := Options{Filenames: []string{file}}
	s, err := o.ormSchema(c, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		input, want string // | marks the cursor
		matches     []string
	}{
		{"FROM|", "FROM |", []string{"Container", "Pod", "WorkTicket", `"other.example/v1/MyWidget"`}},
		{"SELECT 'grün' AS color FROM workt|", "SELECT 'grün' AS color FROM WorkTicket |", []string{"WorkTicket"}},
		{"FROM MyWid|", "FROM MyWid|", []string{`"example.org/v1/MyWidget"`, `"other.example/v1/MyWidget"`}},
		{`from "other.example/v1/MyW|"`, `from "other.example/v1/MyWidget" |`, []string{`"other.example/v1/MyWidget"`}},
		{"FROM Pod p JOIN p.|", "FROM Pod p JOIN p.|", []string{"node", "candidateNodes", "containers", "serviceAccount", "envSecret"}},
		{"FROM Pod LEFT OUTER JOIN Pod.cAnd|", "FROM Pod LEFT OUTER JOIN Pod.candidateNodes |", []string{"candidateNodes"}},
		{`explain "FROM Pod AS x INNER JOIN x.no|de n"`, `explain "FROM Pod AS x INNER JOIN x.node |n"`, []string{"node"}},
		{"FROM Pod p JOIN p.node n JOIN n.assignedP|", "FROM Pod p JOIN p.node n JOIN n.assignedPods |", []string{"assignedPods"}},
		{"FROM Pod p LEFT JOIN p.node n ON n.name = 'worker-a' JOIN n.assignedP|", "FROM Pod p LEFT JOIN p.node n ON n.name = 'worker-a' JOIN n.assignedPods |", []string{"assignedPods"}},
		{"FROM Pod p JOIN Node n VIA p.node ON n.name = 'worker-a' JOIN n.assignedP|", "FROM Pod p JOIN Node n VIA p.node ON n.name = 'worker-a' JOIN n.assignedPods |", []string{"assignedPods"}},
		{"FROM Pod p JOIN p.containers c JOIN c.pod|", "FROM Pod p JOIN p.containers c JOIN c.pod|", []string{"pod", "podTemplate"}},
		{"FROM Pod p JOIN p.serviceAcc|", "FROM Pod p JOIN p.serviceAccount |", []string{"serviceAccount"}},
		{"FROM Pod p JOIN p.service-acc|", "FROM Pod p JOIN p.serviceAccount |", []string{"serviceAccount"}},
		{"FROM Pod p JOIN p.service-|", "FROM Pod p JOIN p.serviceAccount |", []string{"serviceAccount"}},
		{"query FROM WorkTicket t JOIN t.assignedW|", "query FROM WorkTicket t JOIN t.assignedWorker |", []string{"assignedWorker"}},
		{"FROM Pod p JOIN wat.|", "FROM Pod p JOIN wat.|", nil},
		{`FROM "invalid.test/v1/Absent" a JOIN a.|`, `FROM "invalid.test/v1/Absent" a JOIN a.|`, nil},
		{"FROM Pod p WHERE p.name = 'JOIN p.|", "FROM Pod p WHERE p.name = 'JOIN p.|", nil},
		{"FROM Pod p JOIN p.missing|", "FROM Pod p JOIN p.missing|", nil},
	} {
		t.Run(tc.input, func(t *testing.T) {
			left, right, _ := strings.Cut(tc.input, "|")
			line, pos, matches := s.queries().Complete(left+right, len(left))
			if got := line[:pos] + "|" + line[pos:]; got != tc.want {
				t.Fatalf("completed %q, want %q (matches %v)", got, tc.want, matches)
			}
			if !slices.IsSorted(matches) || len(matches) != len(slices.Compact(slices.Clone(matches))) {
				t.Fatalf("unordered or repeated matches: %v", matches)
			}
			if tc.matches == nil && len(matches) != 0 {
				t.Fatalf("unexpected matches: %v", matches)
			}
			for _, name := range tc.matches {
				if !slices.Contains(matches, name) {
					t.Errorf("missing %q in %v", name, matches)
				}
			}
		})
	}
	t.Run("Tab in the line editor", func(t *testing.T) {
		keys := strings.NewReader("FROM \tPod p JOIN p.\tcand\tn\r")
		var screen strings.Builder
		editor := term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{keys, &screen}, "orm> ")
		session := ormSession{options: &o, catalog: c}
		session.setShellCompletion(editor, "", 80)
		line, err := editor.ReadLine()
		if err != nil || line != "FROM Pod p JOIN p.candidateNodes n" {
			t.Fatalf("ReadLine returned %q, %v", line, err)
		}
		for _, want := range []string{"WorkTicket", "Container", "candidateNodes", "node"} {
			if !slices.Contains(strings.Fields(screen.String()), want) {
				t.Errorf("missing completion %q on screen", want)
			}
		}
	})
}
