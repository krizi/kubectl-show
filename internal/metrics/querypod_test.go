package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestQueryPodLifecycle(t *testing.T) {
	for _, tc := range []struct{ outcome, diagnostic string }{
		{"success", ""}, {"invalid-output", "nonnumeric sample"}, {"failed", "HTTP 403"}, {"cancel", "context canceled"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.FormValue("query") == "zero" {
					io.WriteString(w, `{"status":"success","data":{"resultType":"scalar","result":[10,"0"]}}`)
				} else {
					io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
				}
			}))
			defer upstream.Close()
			const name = "kubectl-orm-metrics-abc"
			const jobs = "/apis/batch/v1/namespaces/monitoring/jobs"
			const pods = "/api/v1/namespaces/monitoring/pods"
			var job batchv1.Job
			var creates, deletes atomic.Int32
			var logs strings.Builder
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
				switch {
				case r.Method == "POST" && r.URL.Path == jobs:
					creates.Add(1)
					if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
						t.Error(err)
						http.Error(w, "invalid Job", 400)
						return
					}
					job.Name, job.UID = name, "job-uid"
					p := job.Spec.Template
					if job.Spec.TTLSecondsAfterFinished == nil || job.Spec.ActiveDeadlineSeconds == nil || p.Labels[ReaderLabel] != "run-id" || p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken || len(p.Spec.Containers) != 1 {
						t.Error("invalid metric reader Job")
					}
					if tc.outcome == "success" {
						env := map[string]string{}
						for _, pair := range p.Spec.Containers[0].Env {
							env[pair.Name] = pair.Value
						}
						if err := prometheus.RunReader(ctx, func(k string) string { return env[k] }, &logs); err != nil {
							t.Error(err)
						}
					}
					write(&job)
				case r.Method == "GET" && r.URL.Path == jobs+"/"+name:
					if tc.outcome == "cancel" {
						cancel()
					}
					condition := batchv1.JobComplete
					if tc.outcome == "failed" {
						condition = batchv1.JobFailed
					}
					job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
					write(&job)
				case r.Method == "GET" && r.URL.Path == pods:
					if !strings.Contains(r.URL.Query().Get("labelSelector"), "job-uid") {
						t.Error("Pod lookup missing Job UID")
					}
					p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reader", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&job, batchv1.SchemeGroupVersion.WithKind("Job"))}}}
					p.Status.Phase = corev1.PodSucceeded
					if tc.outcome == "failed" {
						p.Status.Phase = corev1.PodFailed
						p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: readerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "http:403"}}}}
					}
					write(&corev1.PodList{Items: []corev1.Pod{p}})
				case r.Method == "GET" && r.URL.Path == pods+"/reader/log":
					if tc.outcome == "invalid-output" {
						fmt.Fprint(w, `["not a sample",""]`)
					} else {
						io.WriteString(w, logs.String())
					}
				case r.Method == "DELETE" && r.URL.Path == jobs+"/"+name:
					deletes.Add(1)
					var opts metav1.DeleteOptions
					if err := json.NewDecoder(r.Body).Decode(&opts); err != nil || opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != job.UID {
						t.Error("cleanup missing UID precondition")
					}
					write(&metav1.Status{Status: "Success"})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			target := Target{Provider: "prometheus", Connection: Connection{Mode: "queryPod", Pod: Pod{Namespace: "monitoring", Image: "reader:v1"}, Config: prometheus.Config{Endpoint: upstream.URL}}}
			values, err := target.Prometheus(ctx, &rest.Config{Host: api.URL}, "run-id", []string{"zero", "absent", "zero"}, time.Unix(10, 0))
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Fatalf("expected %q, got %v", tc.diagnostic, err)
				}
			} else if err != nil || !slices.Equal(values, []string{"0", "", "0"}) {
				t.Fatalf("measurements %v, err %v", values, err)
			}
			if creates.Load() != 1 || deletes.Load() != 1 {
				t.Fatalf("created %d Jobs and deleted %d", creates.Load(), deletes.Load())
			}
		})
	}
}

func TestReaderProjectsOnlyNamedCredentialKey(t *testing.T) {
	ref := &prometheus.ValueRef{SecretKeyRef: &prometheus.SecretKeyRef{Name: "access", Key: "prom-token"}}
	c := Connection{Pod: Pod{Image: "reader:v1", Namespace: "metrics"}, Config: prometheus.Config{Endpoint: "https://prometheus", Auth: prometheus.Auth{BearerToken: ref}}}
	job, err := readerJob(c, "run", []string{"up"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if len(spec.Volumes) != 1 || len(spec.Containers[0].VolumeMounts) != 1 {
		t.Fatalf("unexpected mounts %+v", spec.Volumes)
	}
	vol := spec.Volumes[0].Secret
	if vol == nil || vol.SecretName != "access" || len(vol.Items) != 1 || vol.Items[0].Key != "prom-token" || !spec.Containers[0].VolumeMounts[0].ReadOnly {
		t.Fatal("invalid secret key projection")
	}
	if ref.File != "" || ref.SecretKeyRef.Name != "access" {
		t.Fatal("reader mutated the catalog credential")
	}
}
