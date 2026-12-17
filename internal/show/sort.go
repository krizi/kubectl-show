package show

import (
	"fmt"
	"sort"
	"time"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/jsonpath"
)

// Sort the selected objects across API pages before emitting their rows.
func sortObjects(objects []*unstructured.Unstructured, field string) error {
	j := jsonpath.New("sort-by").AllowMissingKeys(true)
	if err := j.Parse("{" + orm.NormalizePath(field) + "}"); err != nil {
		return err
	}
	type key struct {
		object  *unstructured.Unstructured
		text    string
		number  resource.Quantity
		numeric bool
		instant time.Time
	}
	keys := make([]key, len(objects))
	allTimestamps := true
	for i, obj := range objects {
		results, err := j.FindResults(obj.Object)
		if err != nil {
			if obj.GroupVersionKind() == orm.CoreSecret {
				return fmt.Errorf("cannot evaluate --sort-by field %q on Secret %q", field, obj.GetName())
			}
			return err
		}
		if len(results) == 0 || len(results[0]) == 0 {
			return fmt.Errorf("--sort-by field %q is missing on %s", field, obj.GetName())
		}
		s := fmt.Sprint(results[0][0].Interface())
		q, err := resource.ParseQuantity(s)
		instant, timeErr := time.Parse(time.RFC3339Nano, s)
		allTimestamps = allTimestamps && timeErr == nil
		keys[i] = key{object: obj, text: s, number: q, numeric: err == nil, instant: instant}
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if allTimestamps {
			return a.instant.Before(b.instant)
		}
		if a.numeric != b.numeric {
			return a.numeric
		}
		if a.numeric {
			return a.number.Cmp(b.number) < 0
		}
		return a.text < b.text
	})
	for i, k := range keys {
		objects[i] = k.object
	}
	return nil
}
