package metrics

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

const ReaderLabel = "kubectl-orm.io/metrics-reader"

const (
	readerName        = "metrics-reader"
	readerResultLimit = 1 << 20
)

func queryPod(ctx context.Context, t *Target, kube *rest.Config, runID string, exprs []string, at time.Time) ([]string, error) {
	if kube == nil {
		return nil, errors.New("queryPod requires a Kubernetes client")
	}
	batch, err := batchclient.NewForConfig(kube)
	if err != nil {
		return nil, err
	}
	core, err := coreclient.NewForConfig(kube)
	if err != nil {
		return nil, err
	}
	var values []string
	for len(exprs) > 0 {
		n, size := 0, 0
		for n < len(exprs) && n < prometheus.MaxReaderExpressions && size+len(exprs[n]) <= 128<<10 {
			size += len(exprs[n])
			n++
		}
		if n == 0 {
			return nil, errors.New("expression is too large for a query Pod")
		}
		job, err := readerJob(t.Connection, runID, exprs[:n], at)
		if err != nil {
			return nil, err
		}
		result, err := runReaderJob(ctx, batch.Jobs(job.Namespace), core.Pods(job.Namespace), job)
		if err != nil {
			return nil, err
		}
		if len(result) != n {
			return nil, errors.New("query Pod returned an unexpected number of values")
		}
		values = append(values, result...)
		exprs = exprs[n:]
	}
	return values, nil
}

func readerJob(conn Connection, runID string, expressions []string, at time.Time) (*batchv1.Job, error) {
	reader := corev1.Container{
		Name: readerName, Image: conn.Pod.Image,
		Command: []string{"/kubectl-orm-metrics-reader"},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot: new(true), RunAsUser: new(int64(65532)), AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("5m"), corev1.ResourceMemory: resource.MustParse("16Mi"),
		}},
	}
	pod := corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: new(false), EnableServiceLinks: new(false)}
	input := prometheus.ReaderInput{Config: conn.Config, Expressions: expressions, At: at}
	for _, field := range []struct {
		name string
		ref  **prometheus.ValueRef
	}{
		{"token", &input.Auth.BearerToken}, {"username", &input.Auth.Username},
		{"password", &input.Auth.Password}, {"ca", &input.TLS.CA},
	} {
		ref := *field.ref
		if ref == nil {
			continue
		}
		if ref.SecretKeyRef == nil {
			return nil, fmt.Errorf("queryPod %s needs a secretKeyRef", field.name)
		}
		dir := "/var/run/kubectl-orm/" + field.name
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: field.name, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: ref.SecretKeyRef.Name, Items: []corev1.KeyToPath{{Key: ref.SecretKeyRef.Key, Path: "value"}}},
		}})
		reader.VolumeMounts = append(reader.VolumeMounts, corev1.VolumeMount{Name: field.name, MountPath: dir, ReadOnly: true})
		*field.ref = &prometheus.ValueRef{File: dir + "/value"}
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	encoded := base64.StdEncoding.EncodeToString(payload)
	for i := 0; len(encoded) > 0; i++ {
		n := min(32<<10, len(encoded))
		reader.Env = append(reader.Env, corev1.EnvVar{Name: fmt.Sprintf("%s%d", prometheus.InputPrefix, i), Value: encoded[:n]})
		encoded = encoded[n:]
	}
	pod.Containers = []corev1.Container{reader}
	marks := map[string]string{ReaderLabel: runID}
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{GenerateName: "kubectl-orm-metrics-", Namespace: conn.Pod.Namespace, Labels: marks},
		Spec: batchv1.JobSpec{
			BackoffLimit: new(int32(0)), ActiveDeadlineSeconds: new(int64(300)), TTLSecondsAfterFinished: new(int32(120)),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: marks}, Spec: pod},
		}}, nil
}

func runReaderJob(ctx context.Context, jobs batchclient.JobInterface, pods coreclient.PodInterface, spec *batchv1.Job) (values []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	job, err := jobs.Create(ctx, spec, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create metric reader Job in %s: %w", spec.Namespace, err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		e := jobs.Delete(cleanup, job.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &job.UID},
			PropagationPolicy: new(metav1.DeletePropagationBackground)})
		if e != nil && !apierrors.IsNotFound(e) {
			err = errors.Join(err, fmt.Errorf("clean up reader Job %s/%s: %w", job.Namespace, job.Name, e))
		}
	}()
	var failed bool
	err = wait.PollUntilContextCancel(ctx, 500*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		status, err := jobs.Get(ctx, job.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if status.UID != job.UID {
			return false, errors.New("reader Job was replaced")
		}
		for _, cond := range status.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				continue
			}
			switch cond.Type {
			case batchv1.JobFailed:
				failed = true
				return true, nil
			case batchv1.JobComplete:
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, fmt.Errorf("wait for reader Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: labels.Set{batchv1.ControllerUidLabel: string(job.UID)}.AsSelector().String()})
	if err != nil {
		return nil, err
	}
	for _, p := range list.Items {
		if !metav1.IsControlledBy(&p, job) {
			continue
		}
		if failed {
			for _, s := range p.Status.ContainerStatuses {
				if s.Name == readerName && s.State.Terminated != nil {
					return nil, fmt.Errorf("reader Job %s/%s: %w", job.Namespace, job.Name, prometheus.DecodeReaderFailure(s.State.Terminated.Message))
				}
			}
			continue
		}
		if p.Status.Phase != corev1.PodSucceeded {
			continue
		}
		body, err := pods.GetLogs(p.Name, &corev1.PodLogOptions{Container: readerName, LimitBytes: new(int64(readerResultLimit + 1))}).Stream(ctx)
		if err != nil {
			return nil, err
		}
		defer body.Close()
		data, err := io.ReadAll(io.LimitReader(body, readerResultLimit+1))
		if err != nil {
			return nil, err
		}
		var samples []*string
		if len(data) > readerResultLimit || json.Unmarshal(data, &samples) != nil || samples == nil {
			return nil, errors.New("invalid metric reader result")
		}
		for _, sample := range samples {
			if sample == nil {
				return nil, errors.New("invalid metric reader sample")
			}
			if *sample != "" {
				n, err := strconv.ParseFloat(*sample, 64)
				if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
					return nil, errors.New("metric reader returned a nonnumeric sample")
				}
				*sample = strconv.FormatFloat(n, 'g', -1, 64)
			}
			values = append(values, *sample)
		}
		return values, nil
	}
	if failed {
		return nil, fmt.Errorf("reader Job %s/%s failed before returning metrics", job.Namespace, job.Name)
	}
	return nil, errors.New("completed metric reader Job has no successful Pod")
}
