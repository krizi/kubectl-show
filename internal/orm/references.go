package orm

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func (e *Association) References(obj *unstructured.Unstructured, resources ...schema.GroupResource) ([]RelationTarget, error) {
	if e.Via == "controllerOwner" {
		return e.controllerReference(obj, false), nil
	}
	if e.Bind == nil {
		var resource schema.GroupResource
		if len(resources) > 0 {
			resource = resources[0]
		}
		refs, err := e.pathReferences(obj.Object, resource)
		if err != nil {
			return nil, fmt.Errorf("relation %q on %s %q: %w", e.ID, obj.GetKind(), obj.GetName(), err)
		}
		return refs, nil
	}
	members, err := e.Scope.AllMembers(obj.Object)
	if err != nil {
		return nil, fmt.Errorf("relation %q on %s %q: %w", e.ID, obj.GetKind(), obj.GetName(), err)
	}
	seen := make(map[RelationTarget]bool)
	var refs []RelationTarget
	for _, member := range members {
		ref, found, err := e.BindingAt(obj.Object, member.Data, false)
		if err != nil {
			return nil, fmt.Errorf("%s %q: %w", obj.GetKind(), obj.GetName(), err)
		}
		target := ref.RelationTarget
		if found && !seen[target] {
			refs = append(refs, target)
			seen[target] = true
		}
	}
	return refs, nil
}

// Authored manifests can link a controller by name before the API assigns UIDs.
func (q *Reader) references(e *Association, obj *unstructured.Unstructured, resource schema.GroupResource) ([]RelationTarget, error) {
	if e.Via == "controllerOwner" {
		return e.controllerReference(obj, q.Local != nil), nil
	}
	return e.References(obj, resource)
}

func (e *Association) controllerReference(obj *unstructured.Unstructured, allowMissingUID bool) []RelationTarget {
	ref := metav1.GetControllerOfNoCopy(obj)
	if ref == nil || ref.Kind != e.From.Kind || (!allowMissingUID && ref.UID == "") || ref.Name == "" {
		return nil
	}
	version, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || version.Group != e.From.Group {
		return nil
	}
	return []RelationTarget{{Name: ref.Name, uid: ref.UID}}
}

type referenceCondition struct {
	path  []string
	value string
}

func (e *Association) MatchesSource(data any) bool {
	for _, condition := range e.whenAny {
		if FieldAt(data, condition.path) == condition.value {
			return true
		}
	}
	return len(e.whenAny) == 0
}

func (e *Association) pathReferences(data any, resource schema.GroupResource) ([]RelationTarget, error) {
	if !e.MatchesSource(data) {
		return nil, nil
	}
	if e.nameTemplate != nil {
		var out strings.Builder
		if err := e.nameTemplate.Execute(&out, map[string]any{"Resource": data}); err != nil {
			return nil, fmt.Errorf("cannot evaluate nameTemplate")
		}
		name := strings.TrimSpace(out.String())
		if name == "" || !e.acceptsName(name) {
			return nil, nil
		}
		return []RelationTarget{{Name: name}}, nil
	}
	var refs []RelationTarget
	seen := make(map[RelationTarget]bool)
	for _, path := range e.Paths {
		results, err := path.FindResults(data)
		if err != nil {
			// JSONPath errors can include the contents of the object being read.
			return nil, fmt.Errorf("cannot evaluate the reference path")
		}
		for _, group := range results {
			for _, result := range group {
				if !result.IsValid() || result.Interface() == nil {
					continue
				}
				ref, err := e.referencedTarget(result.Interface(), resource)
				if err != nil {
					return nil, err
				}
				if ref.Name != "" && e.acceptsName(ref.Name) && !seen[ref] {
					refs = append(refs, ref)
					seen[ref] = true
				}
			}
		}
	}
	return refs, nil
}

func (e *Association) referencedTarget(value any, resource schema.GroupResource) (RelationTarget, error) {
	if e.Via == "nameRef" {
		name, ok := value.(string)
		if !ok {
			return RelationTarget{}, fmt.Errorf("expected a resource name, got %T", value)
		}
		return RelationTarget{Name: name}, nil
	}
	ref, err := parseObjectRef(value, e.DefaultGroupFor(value), e.DefaultKind)
	if err != nil || ref.kind.Group != e.To.Group || ref.target.Name == "" {
		return RelationTarget{}, err
	}
	if (ref.kind.Kind == "" && ref.resource == "") ||
		(ref.kind.Kind != "" && ref.kind.Kind != e.To.Kind) ||
		(ref.resource != "" && resource.Resource != "" && ref.resource != resource.Resource) {
		return RelationTarget{}, nil
	}
	if resource.Resource == "" {
		ref.target.resource = ref.resource
	}
	if e.selects != nil && e.selects.appliesTo(e.To) {
		ref.target.selection, err = e.selects.value(value)
		if err != nil {
			return RelationTarget{}, err
		}
	}
	return ref.target, nil
}

// In the Gateway API an explicitly empty group means the Kubernetes core API.
func (e *Association) DefaultGroupFor(value any) string {
	object, _ := value.(map[string]any)
	if e.preserveEmptyGroup && (object["group"] != nil || object["apiGroup"] != nil) {
		return ""
	}
	return e.DefaultGroup
}

// The resource component is used by e.g. IPAddress parentRef. Match it to
// the RESTMapper's plural, which can be unrelated to the Kind for a CRD.
type objectReference struct {
	kind     schema.GroupKind
	resource string
	target   RelationTarget
}

func ReadObjectRef(value any, defaultGroup, defaultKind string) (schema.GroupKind, string, error) {
	ref, err := parseObjectRef(value, defaultGroup, defaultKind)
	label := ref.kind
	if label.Kind == "" {
		label.Kind = ref.resource
	}
	return label, ref.target.Name, err
}

func parseObjectRef(value any, defaultGroup, defaultKind string) (objectReference, error) {
	if value == nil {
		return objectReference{}, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return objectReference{}, fmt.Errorf("expected an object reference, got %T", value)
	}
	var ref objectReference
	var uid, version, apiGroup string
	for _, field := range []struct {
		key string
		dst *string
	}{
		{"name", &ref.target.Name}, {"kind", &ref.kind.Kind}, {"group", &ref.kind.Group},
		{"apiGroup", &apiGroup}, {"apiVersion", &version}, {"resource", &ref.resource},
		{"namespace", &ref.target.Namespace}, {"uid", &uid},
	} {
		raw := object[field.key]
		if raw == nil {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return objectReference{}, fmt.Errorf("object reference %s must be a string", field.key)
		}
		*field.dst = s
	}
	if ref.target.Name == "" {
		return objectReference{}, nil
	}
	ref.target.uid = types.UID(uid)
	if ref.kind.Kind == "" && ref.resource == "" {
		ref.kind.Kind = defaultKind
	}
	if apiGroup != "" {
		if ref.kind.Group != "" && ref.kind.Group != apiGroup {
			return objectReference{}, fmt.Errorf("object reference API groups disagree")
		}
		ref.kind.Group = apiGroup
	}
	if version != "" {
		gv, err := schema.ParseGroupVersion(version)
		if err != nil || gv.Version == "" || gv.String() != version {
			return objectReference{}, fmt.Errorf("invalid object reference apiVersion")
		}
		if ref.kind.Group != "" && ref.kind.Group != gv.Group {
			return objectReference{}, fmt.Errorf("object reference apiVersion and group disagree")
		}
		ref.kind.Group = gv.Group
	} else if ref.kind.Group == "" {
		ref.kind.Group = defaultGroup
	}
	return ref, nil
}
