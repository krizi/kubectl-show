package metrics

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type usageScope struct {
	kind, namespace string
}

type usageKey struct {
	usageScope
	name string
}

// UsageReader shares one Metrics API sample across an object's columns and
// container rows. Reset starts a new snapshot for the next watch event.
type UsageReader struct {
	client    dynamic.Interface
	mapper    meta.RESTMapper
	resources map[string]schema.GroupVersionResource
	samples   map[usageKey]*unstructured.Unstructured
	listed    map[usageScope]bool // true after a complete LIST, false for get-only access
	first     map[usageScope]string
}

func NewUsageReader(client dynamic.Interface, mapper meta.RESTMapper) *UsageReader {
	return &UsageReader{
		client: client, mapper: mapper,
		resources: make(map[string]schema.GroupVersionResource),
		samples:   make(map[usageKey]*unstructured.Unstructured),
		listed:    make(map[usageScope]bool),
		first:     make(map[usageScope]string),
	}
}

func (r *UsageReader) Reset() {
	clear(r.samples)
	clear(r.listed)
	clear(r.first)
}

// Read returns a Kubernetes quantity, or an empty string for a missing sample.
// An empty container name selects the whole Pod or Node.
func (r *UsageReader) Read(ctx context.Context, obj *unstructured.Unstructured, containerName, metric string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if metric != "cpu" && metric != "memory" {
		return "", fmt.Errorf("unknown usage metric %q (expected cpu or memory)", metric)
	}
	if obj == nil || obj.GetName() == "" {
		return "", errors.New("usage requires a named resource")
	}
	key := usageKey{usageScope{kind: obj.GetKind() + "Metrics"}, obj.GetName()}
	switch obj.GroupVersionKind() {
	case schema.GroupVersionKind{Version: "v1", Kind: "Pod"}:
		key.namespace = obj.GetNamespace()
		if key.namespace == "" {
			return "", errors.New("pod usage requires a namespace")
		}
	case schema.GroupVersionKind{Version: "v1", Kind: "Node"}:
		if containerName != "" {
			return "", errors.New("node usage has no containers")
		}
	default:
		return "", errors.New("the Metrics API serves usage for core/v1 Pods and Nodes")
	}

	sample, err := r.sample(ctx, key)
	if err != nil || sample == nil {
		return "", err
	}
	return SampleValue(sample, containerName, metric)
}

// SampleValue formats the same Kubernetes measurement from a live response or a file.
func SampleValue(sample *unstructured.Unstructured, containerName, metric string) (string, error) {
	if sample == nil {
		return "", nil
	}
	if sample.GetKind() == "PodMetrics" {
		return podUsage(sample.Object, containerName, metric)
	}
	value, err := usageQuantity(sample.Object, metric)
	if err != nil || value == nil {
		return "", err
	}
	return value.String(), nil
}

// Prefetch groups distinct visible objects by metrics collection. Multiple columns
// or containers on a single Pod still use just one named GET.
func (r *UsageReader) Prefetch(ctx context.Context, objects []*unstructured.Unstructured) error {
	for _, obj := range objects {
		scope := usageScope{obj.GetKind() + "Metrics", obj.GetNamespace()}
		if _, attempted := r.listed[scope]; attempted {
			continue
		}
		name := obj.GetName()
		if prior, seen := r.first[scope]; seen && prior != name {
			if err := r.list(ctx, scope); err != nil {
				return err
			}
		} else {
			r.first[scope] = name
		}
	}
	return nil
}

func (r *UsageReader) resource(scope usageScope) (schema.GroupVersionResource, error) {
	if r.client == nil || r.mapper == nil {
		return schema.GroupVersionResource{}, errors.New("the Metrics API requires a Kubernetes client")
	}
	gvr, known := r.resources[scope.kind]
	if !known {
		kind := schema.GroupKind{Group: "metrics.k8s.io", Kind: scope.kind}
		mapping, err := r.mapper.RESTMapping(kind, "v1", "v1beta1")
		if err != nil {
			if meta.IsNoMatchError(err) {
				command := "kubectl top nodes"
				if scope.namespace != "" {
					command = "kubectl top pods"
				}
				return schema.GroupVersionResource{}, fmt.Errorf("Kubernetes Metrics API unavailable (check with %s): %w", command, err)
			}
			return schema.GroupVersionResource{}, fmt.Errorf("discover %s: %w", kind, err)
		}
		gvr = mapping.Resource
		r.resources[scope.kind] = gvr
	}
	return gvr, nil
}

func (r *UsageReader) list(ctx context.Context, scope usageScope) error {
	gvr, err := r.resource(scope)
	if err != nil {
		return err
	}
	endpoint := r.client.Resource(gvr).Namespace(scope.namespace)
	opts := metav1.ListOptions{Limit: 500}
	samples := make(map[usageKey]*unstructured.Unstructured)
	for {
		page, err := endpoint.List(ctx, opts)
		if apierrors.IsForbidden(err) || apierrors.IsMethodNotSupported(err) {
			r.listed[scope] = false
			return nil
		}
		if err != nil {
			return fmt.Errorf("list %s metrics: %w", gvr, err)
		}
		if page.GetAPIVersion() != gvr.GroupVersion().String() || page.GetKind() != scope.kind+"List" {
			return fmt.Errorf("unexpected response type for %s collection", scope.kind)
		}
		for i := range page.Items {
			obj := &page.Items[i]
			if obj.GetKind() != scope.kind || obj.GetAPIVersion() != page.GetAPIVersion() || obj.GetNamespace() != scope.namespace || obj.GetName() == "" {
				return fmt.Errorf("invalid item in %s collection", scope.kind)
			}
			key := usageKey{scope, obj.GetName()}
			if _, alreadyRead := r.samples[key]; !alreadyRead {
				samples[key] = obj
			}
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			maps.Copy(r.samples, samples)
			r.listed[scope] = true
			return nil
		}
	}
}

func (r *UsageReader) sample(ctx context.Context, key usageKey) (*unstructured.Unstructured, error) {
	if sample, cached := r.samples[key]; cached || r.listed[key.usageScope] {
		return sample, nil
	}
	gvr, err := r.resource(key.usageScope)
	if err != nil {
		return nil, err
	}
	endpoint := r.client.Resource(gvr).Namespace(key.namespace)
	sample, err := endpoint.Get(ctx, key.name, metav1.GetOptions{})
	if err != nil {
		if !missingSample(err, key) {
			return nil, fmt.Errorf("read %s metrics: %w", gvr.GroupVersion(), err)
		}
		sample = nil
	} else if sample.GetAPIVersion() != gvr.GroupVersion().String() || sample.GetKind() != key.kind {
		return nil, fmt.Errorf("unexpected response type for %s", key.kind)
	}
	r.samples[key] = sample
	return sample, nil
}

// Metrics Server uses "namespace/name" for a Pod that has no sample yet. A
// 404 for an unavailable API group or an unexpected HTTP response is an error.
func missingSample(err error, key usageKey) bool {
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || apierrors.IsUnexpectedServerError(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && (details.Name == key.name || details.Name == key.namespace+"/"+key.name)
}

func podUsage(obj map[string]any, containerName, metric string) (string, error) {
	containers, ok := obj["containers"].([]any)
	if !ok {
		return "", errors.New("PodMetrics containers must be a list")
	}
	var total *resource.Quantity
	for _, item := range containers {
		container, ok := item.(map[string]any)
		name, _ := container["name"].(string)
		if !ok || name == "" {
			return "", errors.New("PodMetrics contains an invalid container")
		}
		if containerName != "" && containerName != name {
			continue
		}
		value, err := usageQuantity(container, metric)
		if err != nil || value == nil {
			// An incomplete set of measurements cannot give a Pod total.
			return "", err
		}
		if containerName != "" {
			return value.String(), nil
		}
		if total == nil {
			total = value
		} else {
			total.Add(*value)
		}
	}
	if total == nil {
		return "", nil
	}
	return total.String(), nil
}

func usageQuantity(obj map[string]any, metric string) (*resource.Quantity, error) {
	usage, found := obj["usage"]
	if !found {
		return nil, errors.New("metric sample has no usage object")
	}
	fields, ok := usage.(map[string]any)
	if !ok {
		return nil, errors.New("metrics usage must be an object")
	}
	raw, found := fields[metric]
	if !found {
		return nil, nil
	}
	var s string
	switch v := raw.(type) {
	case string:
		s = v
	case int64:
		s = strconv.FormatInt(v, 10)
	case float64:
		s = strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return nil, fmt.Errorf("invalid %s usage quantity", metric)
	}
	q, err := resource.ParseQuantity(s)
	if err != nil || q.Sign() < 0 {
		return nil, fmt.Errorf("invalid %s usage quantity", metric)
	}
	return &q, nil
}
