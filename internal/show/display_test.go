package show

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (c *Catalog) table(keys, names []string, kinds ...schema.GroupVersionKind) (*tableView, error) {
	var kind schema.GroupVersionKind
	if len(kinds) > 0 {
		kind = kinds[0]
	} else {
		for i := len(keys) - 1; i >= 0; i-- {
			if resolved, err := c.RelationIndex().Resolve(keys[i]); err == nil {
				kind = resolved
				break
			}
		}
	}
	return c.tableSelections(keys, displaySelections(names, nil), kind)
}

func (c *Catalog) queryViews(plan *queryPlan, names []string) (map[schema.GroupVersionKind]*tableView, error) {
	return c.queryTables(plan, displaySelections(names, nil))
}
