package metrics

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
	kubenet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
)

// Prometheus evaluates instant queries and keeps their input order. An empty
// value means that there was no finite measurement at the evaluation time.
func (t *Target) Prometheus(ctx context.Context, kube *rest.Config, runID string, exprs []string, at time.Time) ([]string, error) {
	if err := t.Validate(""); err != nil {
		return nil, err
	}
	if t.Provider != "prometheus" {
		return nil, errors.New("PromQL requires a prometheus target")
	}
	return prometheus.Evaluate(ctx, exprs, at, func(ctx context.Context, unique []string, at time.Time) ([]string, error) {
		return t.fetch(ctx, kube, runID, unique, at)
	})
}

func (t *Target) fetch(ctx context.Context, kube *rest.Config, runID string, exprs []string, at time.Time) ([]string, error) {
	c := t.Connection
	switch c.Mode {
	case "queryPod":
		if kube == nil {
			return nil, errors.New("queryPod requires a Kubernetes connection")
		}
		return queryPod(ctx, t, kube, runID, exprs, at)
	case "serviceProxy":
		if kube == nil {
			return nil, errors.New("serviceProxy requires a Kubernetes connection")
		}
		server, _, err := rest.DefaultServerUrlFor(kube)
		if err != nil {
			return nil, errors.New("invalid Kubernetes API server URL")
		}
		client, err := rest.HTTPClientFor(kube)
		if err != nil {
			return nil, errors.New("cannot configure Kubernetes API authentication or TLS")
		}
		service := kubenet.JoinSchemeNamePort(c.Service.Scheme, c.Service.Name, c.Service.Port)
		queryURL := server.JoinPath("api", "v1", "namespaces", c.Service.Namespace, "services", service, "proxy", "api", "v1", "query")
		return prometheus.QueryHTTP(ctx, client, queryURL, http.MethodGet, "", exprs, at)
	default:
		return c.Fetch(ctx, exprs, at)
	}
}
