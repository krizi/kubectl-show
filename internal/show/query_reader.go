package show

import (
	"time"

	"github.com/krizi/kubectl-orm/internal/orm"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

func (q *queryReader) renderTime() time.Time {
	if q != nil && !q.renderAt.IsZero() {
		return q.renderAt
	}
	return time.Now()
}

type queryReader struct {
	orm.Reader
	catalog  *Catalog
	metrics  *metricRun
	renderAt time.Time
}

func (q *queryReader) useCatalog(c *Catalog) {
	q.catalog = c
	if c != nil {
		q.Reader.Catalog = &c.Catalog
	} else {
		q.Reader.Catalog = nil
	}
}

func newQueryReader(client dynamic.Interface, metadataClient metadata.Interface, mapper meta.RESTMapper, mappings map[schema.GroupVersionKind]*meta.RESTMapping, chunkSize int64, namespace string) *queryReader {
	return &queryReader{Reader: *orm.NewReader(client, metadataClient, mapper, mappings, chunkSize, namespace), renderAt: time.Now()}
}

func (q *queryReader) reset() {
	q.Reader.Reset()
	q.renderAt = time.Now()
	if q.metrics != nil {
		q.metrics.reset()
	}
}
