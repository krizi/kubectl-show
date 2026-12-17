// Package crd validates plugin manifests against the same CRDs installed by kubectl.
package crd

import (
	"embed"
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"k8s.io/kube-openapi/pkg/validation/strfmt"
	"k8s.io/kube-openapi/pkg/validation/validate"
	"sigs.k8s.io/yaml"
)

//go:embed *.yaml
var files embed.FS

var schemas = sync.OnceValues(func() (map[string]*spec.Schema, error) {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil, err
	}
	result := make(map[string]*spec.Schema)
	for _, entry := range entries {
		data, err := files.ReadFile(entry.Name())
		if err != nil {
			return nil, err
		}
		var def struct {
			Spec struct {
				Names    struct{ Kind string }
				Versions []struct {
					Schema struct{ OpenAPIV3Schema spec.Schema }
				}
			}
		}
		if err := yaml.Unmarshal(data, &def); err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		if len(def.Spec.Versions) != 1 || def.Spec.Names.Kind == "" {
			return nil, fmt.Errorf("invalid embedded CRD %s", entry.Name())
		}
		s := &def.Spec.Versions[0].Schema.OpenAPIV3Schema
		if def.Spec.Names.Kind == "Resource" {
			completeEntitySchema(s)
		}
		result[def.Spec.Names.Kind] = s
	}
	return result, nil
})

func completeEntitySchema(s *spec.Schema) {
	entity := s.Properties["spec"].Properties["entity"]
	// Structural CRDs must be finite. Locally each nested descriptor can
	// reuse the same schema, however deeply components or collections nest.
	property := entity.Properties["properties"].AdditionalProperties.Schema
	property.AdditionalProperties = &spec.SchemaOrBool{Allows: false}
	property.Properties["properties"].AdditionalProperties.Schema = property
	property.Properties["items"] = *property
	property.Properties["values"] = *property

	// Match strict Kubernetes field validation for the resolver options.
	association := entity.Properties["associations"].Items.Schema
	join := association.Properties["join"]
	join.AdditionalProperties = &spec.SchemaOrBool{Allows: false}
	association.Properties["join"] = join
}

func Validate(kind string, data []byte) error {
	definitions, err := schemas()
	if err != nil {
		return err
	}
	s := definitions[kind]
	if s == nil {
		return fmt.Errorf("no CRD for kind %q", kind)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	return validate.AgainstSchema(s, object, strfmt.Default)
}
