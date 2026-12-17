package metrics

import (
	"errors"
	"strconv"

	"github.com/distribution/reference"
	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
	"k8s.io/apimachinery/pkg/util/validation"
)

// A Target is identified by its manifest's metadata.name. Credentials are resolved only when a
// selected view actually needs the connection.
type Target struct {
	Provider   string     `yaml:"provider"`
	Connection Connection `yaml:"connection"`
}

type Connection struct {
	Mode              string `yaml:"mode"`
	prometheus.Config `yaml:",inline"`
	Service           Service `yaml:"service"`
	Pod               Pod     `yaml:"pod"`
}

type Service struct {
	Namespace string `yaml:"namespace"`
	Name      string `yaml:"name"`
	Port      string `yaml:"port"`
	Scheme    string `yaml:"scheme"`
}

type Pod struct {
	Namespace string `yaml:"namespace"`
	Image     string `yaml:"image"`
}

// Validate checks a definition offline. Relative file references are anchored
// to the target's catalog root, regardless of the caller's cwd.
func (t *Target) Validate(baseDir string) error {
	if t == nil {
		return errors.New("missing target definition")
	}
	c := &t.Connection
	switch t.Provider {
	case "metricsServer":
		if *c != (Connection{}) {
			return errors.New("metricsServer uses the active Kubernetes connection")
		}
		return nil
	case "prometheus":
	default:
		return errors.New("target provider must be prometheus or metricsServer")
	}
	if c.Mode == "serviceProxy" {
		if c.Config != (prometheus.Config{}) || c.Pod != (Pod{}) {
			return errors.New("serviceProxy uses connection.service and the active Kubernetes credentials")
		}
		return c.Service.validate()
	}
	if c.Service != (Service{}) {
		return errors.New("connection.service requires serviceProxy mode")
	}
	if c.Mode != "httpProxy" && c.ProxyURL != "" {
		return errors.New("connection.proxyURL requires httpProxy mode")
	}
	if c.Mode != "queryPod" && c.Pod != (Pod{}) {
		return errors.New("connection.pod requires queryPod mode")
	}
	switch c.Mode {
	case "direct":
	case "httpProxy":
		if c.ProxyURL == "" {
			return errors.New("httpProxy requires an HTTP(S) proxyURL with only a host and optional port")
		}
	case "queryPod":
		if len(validation.IsDNS1123Label(c.Pod.Namespace)) != 0 {
			return errors.New("queryPod requires a valid pod.namespace")
		}
		if _, err := reference.ParseNormalizedNamed(c.Pod.Image); err != nil {
			return errors.New("queryPod requires a valid reader image reference")
		}
		return c.Config.Validate(validatePodCredential)
	default:
		return errors.New("Prometheus connection mode must be direct, httpProxy, serviceProxy or queryPod")
	}
	return c.Config.ValidateLocal(baseDir)
}

func validatePodCredential(ref *prometheus.ValueRef) error {
	if ref.Env != "" || ref.File != "" || ref.SecretKeyRef == nil {
		return errors.New("queryPod requires a secretKeyRef in the reader namespace")
	}
	if len(validation.IsDNS1123Subdomain(ref.SecretKeyRef.Name)) != 0 || len(validation.IsConfigMapKey(ref.SecretKeyRef.Key)) != 0 {
		return errors.New("invalid secretKeyRef name or key")
	}
	return nil
}

func (s Service) validate() error {
	if len(validation.IsDNS1123Label(s.Namespace)) != 0 || len(validation.IsDNS1123Label(s.Name)) != 0 {
		return errors.New("serviceProxy requires valid service.namespace and service.name")
	}
	if s.Scheme != "" && s.Scheme != "http" && s.Scheme != "https" {
		return errors.New("service.scheme must be http or https")
	}
	if s.Port != "" {
		p, err := strconv.ParseUint(s.Port, 10, 16)
		if (err != nil || p == 0) && len(validation.IsValidPortName(s.Port)) != 0 {
			return errors.New("service.port must be a Kubernetes port name or a port number from 1 to 65535")
		}
	}
	return nil
}
