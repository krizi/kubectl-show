package show

import (
	"github.com/krizi/kubectl-orm/internal/orm"
)

type rowGroupSpec struct {
	orm.ProjectionSpec `yaml:",inline"`
	SelectorMatches    string        `yaml:"selectorMatches"`
	Virtual            *orm.KindSpec `yaml:"virtual"`
	Columns            []columnSpec  `yaml:"columns"`
}
