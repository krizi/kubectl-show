// Package prometheus implements HTTP instant queries and the in-cluster reader protocol.
package prometheus

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Config holds the endpoint settings shared by the CLI and the reader.
type Config struct {
	Endpoint string `yaml:"endpoint"`
	ProxyURL string `yaml:"proxyURL" json:"-"`
	Auth     Auth   `yaml:"auth"`
	TLS      TLS    `yaml:"tls"`
}

type Auth struct {
	BearerToken *ValueRef `yaml:"bearerToken"`
	Username    *ValueRef `yaml:"username"`
	Password    *ValueRef `yaml:"password"`
}

type TLS struct {
	CA *ValueRef `yaml:"ca"`
}

type ValueRef struct {
	Env          string        `yaml:"env"`
	File         string        `yaml:"file"`
	SecretKeyRef *SecretKeyRef `yaml:"secretKeyRef"`
}

type SecretKeyRef struct {
	Name string `yaml:"name"`
	Key  string `yaml:"key"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateLocal resolves file references relative to the catalog directory.
func (c Config) ValidateLocal(baseDir string) error {
	return c.Validate(func(ref *ValueRef) error { return ref.resolveLocal(baseDir) })
}

// Validate checks the HTTP settings and applies the transport's credential rules.
func (c Config) Validate(checkRef func(*ValueRef) error) error {
	if c.ProxyURL != "" {
		proxy, err := httpURL(c.ProxyURL)
		if err != nil || proxy.Path != "" && proxy.Path != "/" {
			return errors.New("httpProxy requires an HTTP(S) proxyURL with only a host and optional port")
		}
	}
	endpoint, err := httpURL(c.Endpoint)
	if err != nil {
		return fmt.Errorf("connection.endpoint: %w", err)
	}
	if endpoint.Scheme != "https" && (c.Auth != (Auth{}) || c.TLS.CA != nil) {
		return errors.New("a target with authentication or a CA requires an HTTPS endpoint")
	}
	if (c.Auth.Username == nil) != (c.Auth.Password == nil) || c.Auth.BearerToken != nil && c.Auth.Username != nil {
		return errors.New("connection.auth requires either bearerToken or both username and password")
	}
	for _, field := range []struct {
		name string
		ref  *ValueRef
	}{{"auth.bearerToken", c.Auth.BearerToken}, {"auth.username", c.Auth.Username}, {"auth.password", c.Auth.Password}, {"tls.ca", c.TLS.CA}} {
		if field.ref != nil {
			if err := checkRef(field.ref); err != nil {
				return fmt.Errorf("connection.%s: %w", field.name, err)
			}
		}
	}
	return nil
}

func httpURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(raw, "?#\\") || strings.ContainsAny(u.Path, "\r\n\t\x00\\") {
		return nil, errors.New("expected an absolute HTTP(S) URL without credentials, query or fragment")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("invalid URL port")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("empty URL port")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return nil, errors.New("URL path must not contain dot segments")
		}
	}
	return u, nil
}

func (v *ValueRef) resolveLocal(baseDir string) error {
	if v.SecretKeyRef != nil || (v.Env == "") == (v.File == "") {
		return errors.New("choose exactly one local env or file reference")
	}
	if v.Env != "" && !envName.MatchString(v.Env) {
		return errors.New("invalid environment variable name")
	}
	if v.File != "" {
		if strings.ContainsAny(v.File, "\x00\r\n") {
			return errors.New("invalid file path")
		}
		if baseDir != "" && !filepath.IsAbs(v.File) {
			p, err := filepath.Abs(filepath.Join(baseDir, v.File))
			if err != nil {
				return errors.New("cannot resolve relative file path")
			}
			v.File = p
		}
	}
	return nil
}
