package orm

import (
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func IsIdentifier(name string) bool { return identifier.MatchString(name) }

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ObjectKey(o *unstructured.Unstructured) string {
	return o.GetAPIVersion() + "|" + Label(o) + "|" + string(o.GetUID())
}

type QueryIdentity struct {
	ObjectCacheKey
	uid types.UID
}

func IdentityOf(obj *unstructured.Unstructured) QueryIdentity {
	return QueryIdentity{CacheKey(obj), obj.GetUID()}
}
