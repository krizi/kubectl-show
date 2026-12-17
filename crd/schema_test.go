package crd

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestResourceEntitySchema(t *testing.T) {
	const entity = `kind: Resource
spec:
  entity:
    name: Sample
    source:
      apiVersion: example.org/v1
      kind: Sample
`
	const nested = `    properties:
      settings:
        type: component
        properties:
          groups:
            type: map
            values:
              type: list
              items:
                type: component
                properties:
                  key:
                    type: string
`
	const association = `    associations:
      - name: owner
        many-to-one:
          entity: Pod
        inverse: samples
        join:
          via: nameRef
          path: .spec.owner
`
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{"recursive component and collections", nested, true},
		{"invalid nested component member", strings.Replace(nested, "type: map", "type: strng", 1), false},
		{"invalid deep type", strings.Replace(nested, "type: string", "type: strng", 1), false},
		{"list with values", strings.Replace(nested, "items:", "values:", 1), false},
		{"unknown deep field", strings.Replace(nested, "type: string", "type: string\n                    requiredField: true", 1), false},
		{"component without members", strings.Replace(nested, "type: string", "type: component", 1), false},
		{"inverse on association", association, true},
		{"inverse in resolver", association + "          inverse: wrong\n", false},
		{"target in resolver", association + "          to:\n            entity: Pod\n", false},
		{"unknown resolver field", association + "          patth: .spec.owner\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := yaml.YAMLToJSON([]byte(entity + tc.fields))
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate("Resource", doc); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}
