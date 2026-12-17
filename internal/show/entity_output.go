package show

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/krizi/kubectl-orm/internal/orm"
)

func (o *Options) ormSchema(c *Catalog, in io.Reader, policyPath string) (*ormSnapshot, error) {
	if len(o.Filenames) == 0 {
		return c.schemaSnapshot(), nil
	}
	infos, _, err := o.localInputs(in, true, policyPath)
	if err != nil {
		return nil, err
	}
	kinds, err := c.IndexFileKinds(infos)
	if err != nil {
		return nil, err
	}
	s := c.schemaSnapshot()
	s.Local.Kinds = kinds
	return s, nil
}

func (s *ormSnapshot) writeEntities(w io.Writer) error {
	out := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(out, "ENTITY\tSOURCE\tTYPE"); err != nil {
		return err
	}
	for _, entity := range s.EntityTypes() {
		category := "resource"
		if s.catalog.Virtual[entity.Kind] != nil {
			category = "virtual"
		}
		if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", entity.Name, orm.KindName(entity.Kind), category); err != nil {
			return err
		}
	}
	return out.Flush()
}

// A mapped list or map has an element type which can itself be a component
// or collection. List the members a query can access after joining it.
func describeProperty(out io.Writer, name string, p *orm.Property) error {
	required := ""
	if p.Required {
		required = "required"
	}
	if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", name, p.Kind, p.Path, required); err != nil {
		return err
	}
	for _, member := range slices.Sorted(maps.Keys(p.Members)) {
		if err := describeProperty(out, name+"."+member, p.Members[member]); err != nil {
			return err
		}
	}
	if p.Element != nil {
		suffix := "[]"
		if p.Kind == "map" {
			suffix = "[key]"
		}
		return describeProperty(out, name+suffix, p.Element)
	}
	return nil
}

func (s *ormSnapshot) describeEntity(w io.Writer, name string) error {
	kind, err := s.EntityKind(name)
	if err != nil {
		return err
	}
	c := s.catalog
	var formatted strings.Builder
	out := tabwriter.NewWriter(&formatted, 0, 4, 2, ' ', 0)
	fmt.Fprintf(out, "Entity\t%s\nSource\t%s\n", c.EntityName(kind), orm.KindName(kind))
	if v := c.Virtual[kind]; v != nil {
		fmt.Fprintf(out, "Virtual parent\t%s\n", c.EntityName(v.Parent))
	}
	fmt.Fprintf(out, "ID\t%s\n\n", strings.Join(c.EntityID(kind), ", "))
	fmt.Fprintln(out, "PROPERTY\tTYPE\tPATH\tCONSTRAINT")
	for _, key := range orm.EntityColumns {
		typ := "string"
		switch key {
		case "id":
			typ = "entity key"
		case "document":
			typ = "JSON"
		}
		fmt.Fprintf(out, "%s\t%s\t\t\n", key, typ)
	}
	if m := c.Model(kind); m != nil {
		for _, key := range slices.Sorted(maps.Keys(m.Properties)) {
			if err := describeProperty(out, key, m.Properties[key]); err != nil {
				return err
			}
		}
	}
	generated := c.Virtual[kind].GeneratedProperties()
	for _, prop := range slices.Sorted(maps.Keys(generated)) {
		if m := c.Model(kind); m != nil && m.Properties[prop] != nil {
			continue
		}
		fmt.Fprintf(out, "%s\t%s\t.%s\tvirtual\n", prop, generated[prop], prop)
	}
	fmt.Fprintln(out, "\nRELATION\tTARGET\tCARDINALITY\tRESOLVER")
	var relations []string
	for _, step := range s.NamedRelations(kind) {
		target := c.EntityName(step.Target())
		if step.Edge.AnyTarget && !step.Reverse && len(step.Edge.MatchKinds) == 0 {
			target = "* (use JOIN kind VIA alias.relation)"
		}
		relations = append(relations, strings.Join([]string{step.Name(), target, step.Cardinality(), step.Resolver()}, "\t"))
	}
	slices.Sort(relations)
	for _, line := range slices.Compact(relations) {
		fmt.Fprintln(out, line)
	}
	if err := out.Flush(); err != nil {
		return err
	}
	_, err = io.WriteString(w, formatted.String())
	return err
}

func (c *Catalog) schemaSnapshot() *ormSnapshot { return c.querySnapshot(c.Catalog.SchemaSnapshot()) }
