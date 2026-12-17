package show

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func usesSelectorRows(views map[schema.GroupVersionKind]*tableView) bool {
	for _, view := range views {
		if len(view.selectorRows) > 0 {
			return true
		}
	}
	return false
}
