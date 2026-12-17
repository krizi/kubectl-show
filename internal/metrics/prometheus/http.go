package prometheus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sync/errgroup"
)

const (
	// MaxExpressionBytes bounds a rendered expression before any transport is opened.
	MaxExpressionBytes    = 64 << 10
	maxResponseBytes      = 1 << 20
	maxRefBytes           = 1 << 20
	requestTimeout        = 15 * time.Second
	maxConcurrentRequests = 4
)

// Only these numeric diagnostics may be carried through reader Job logs.
type promHTTPStatus int

func (status promHTTPStatus) Error() string {
	return fmt.Sprintf("Prometheus request returned HTTP %d", int(status))
}

type promSeriesCount int

func (count promSeriesCount) Error() string {
	return fmt.Sprintf("PromQL returned %d series for one cell; aggregate the query to one value", int(count))
}

// Evaluate validates the batch before opening a connection, fetches each
// distinct expression once, and restores the original cell order.
func Evaluate(ctx context.Context, exprs []string, at time.Time, fetch func(context.Context, []string, time.Time) ([]string, error)) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var unique []string
	index := make(map[string]int)
	for _, expr := range exprs {
		if len(expr) > MaxExpressionBytes {
			return nil, fmt.Errorf("PromQL expression exceeds %d bytes", MaxExpressionBytes)
		}
		if _, exists := index[expr]; !exists && strings.TrimSpace(expr) != "" {
			index[expr] = len(unique)
			unique = append(unique, expr)
		}
	}
	values := make([]string, len(exprs))
	if len(unique) == 0 {
		return values, nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	samples, err := fetch(ctx, unique, at)
	if err != nil {
		return nil, err
	}
	if len(samples) != len(unique) {
		return nil, errors.New("expected one Prometheus result per expression")
	}
	for i, expr := range exprs {
		if k, exists := index[expr]; exists {
			values[i] = samples[k]
		}
	}
	return values, nil
}

// Fetch reads an endpoint whose settings have passed Validate.
func (c Config) Fetch(ctx context.Context, exprs []string, at time.Time) ([]string, error) {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: requestTimeout,
		ForceAttemptHTTP2:   true,
	}
	defer transport.CloseIdleConnections()
	if c.ProxyURL != "" {
		proxy, _ := httpURL(c.ProxyURL) // Both URLs passed validation before this connection was selected.
		transport.Proxy = http.ProxyURL(proxy)
	}
	if c.TLS.CA != nil {
		ca, err := c.TLS.CA.read()
		if err != nil {
			return nil, fmt.Errorf("target CA: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM([]byte(ca)) {
			return nil, errors.New("target CA contains no PEM certificate")
		}
		transport.TLSClientConfig.RootCAs = roots
	}
	header, err := c.Auth.header()
	if err != nil {
		return nil, err
	}
	base, _ := httpURL(c.Endpoint)
	return QueryHTTP(ctx, &http.Client{Transport: transport}, base.JoinPath("api", "v1", "query"), http.MethodPost, header, exprs, at)
}

func (v *ValueRef) read() (string, error) {
	if v.Env != "" {
		value, found := os.LookupEnv(v.Env)
		if !found {
			return "", fmt.Errorf("environment variable %s is unset", v.Env)
		}
		if len(value) > maxRefBytes {
			return "", errors.New("referenced value is too large")
		}
		return value, nil
	}
	info, err := os.Stat(v.File)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("cannot read referenced file")
	}
	f, err := os.Open(v.File)
	if err != nil {
		return "", errors.New("cannot open referenced file")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRefBytes+1))
	if err != nil || len(data) > maxRefBytes {
		return "", errors.New("cannot read referenced file within size limit")
	}
	return string(data), nil
}

func (a Auth) header() (string, error) {
	if a.BearerToken != nil {
		raw, err := a.BearerToken.read()
		if err != nil {
			return "", fmt.Errorf("target bearer token: %w", err)
		}
		token := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
		if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
			return "", errors.New("target bearer token contains invalid characters or is empty")
		}
		return "Bearer " + token, nil
	}
	if a.Username == nil {
		return "", nil
	}
	user, err := a.Username.read()
	if err != nil {
		return "", fmt.Errorf("target username: %w", err)
	}
	password, err := a.Password.read()
	if err != nil {
		return "", fmt.Errorf("target password: %w", err)
	}
	user = strings.TrimSuffix(strings.TrimSuffix(user, "\n"), "\r")
	password = strings.TrimSuffix(strings.TrimSuffix(password, "\n"), "\r")
	if strings.Contains(user, ":") || strings.ContainsFunc(user, unicode.IsControl) || strings.ContainsFunc(password, unicode.IsControl) {
		return "", errors.New("invalid target Basic authentication credentials")
	}
	req := &http.Request{Header: make(http.Header)}
	req.SetBasicAuth(user, password)
	return req.Header.Get("Authorization"), nil
}

func QueryHTTP(ctx context.Context, original *http.Client, endpoint *url.URL, method, authorization string, exprs []string, at time.Time) ([]string, error) {
	// client-go may return http.DefaultClient. Keep redirect and timeout policy
	// local to this endpoint, including on requests authenticated by kubeconfig.
	client := *original
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout == 0 || client.Timeout > requestTimeout {
		client.Timeout = requestTimeout
	}
	values := make([]string, len(exprs))
	group, requests := errgroup.WithContext(ctx)
	group.SetLimit(maxConcurrentRequests)
	timestamp := at.UTC().Format(time.RFC3339Nano)
	for i, expr := range exprs {
		if requests.Err() != nil {
			break
		}
		group.Go(func() error {
			params := url.Values{"query": {expr}, "time": {timestamp}}
			value, err := instantQuery(requests, &client, endpoint, method, authorization, params)
			if err == nil {
				values[i] = value
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func instantQuery(ctx context.Context, client *http.Client, endpoint *url.URL, method, authorization string, params url.Values) (string, error) {
	u := *endpoint
	var body io.Reader
	if method == http.MethodGet {
		u.RawQuery = params.Encode()
	} else {
		body = strings.NewReader(params.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return "", errors.New("cannot construct Prometheus request")
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", errors.New("Prometheus request timed out")
		}
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return "", errors.New("Prometheus connection failed TLS certificate verification")
		}
		// url.Error and upstream error bodies can contain the expanded query.
		return "", errors.New("Prometheus connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", promHTTPStatus(resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", errors.New("cannot read Prometheus response")
	}
	if len(data) > maxResponseBytes {
		return "", errors.New("Prometheus response exceeds the size limit")
	}
	return sampleValue(data)
}

func sampleValue(body []byte) (string, error) {
	var reply struct {
		Status string
		Data   struct {
			ResultType string
			Result     json.RawMessage
		}
	}
	if json.Unmarshal(body, &reply) != nil || reply.Status == "" {
		return "", errors.New("invalid Prometheus response")
	}
	if reply.Status != "success" {
		return "", errors.New("Prometheus could not evaluate the query")
	}
	point := reply.Data.Result
	switch reply.Data.ResultType {
	case "scalar":
	case "vector":
		var series []struct{ Value json.RawMessage }
		if json.Unmarshal(point, &series) != nil || series == nil {
			return "", errors.New("invalid Prometheus vector")
		}
		switch len(series) {
		case 0:
			return "", nil
		case 1:
			point = series[0].Value
		default:
			return "", promSeriesCount(len(series))
		}
	default:
		return "", errors.New("PromQL must return a scalar or a single numeric vector sample")
	}
	var pair []json.RawMessage
	var raw string
	if json.Unmarshal(point, &pair) != nil || len(pair) != 2 || json.Unmarshal(pair[1], &raw) != nil {
		return "", errors.New("invalid Prometheus sample")
	}
	if _, err := strconv.ParseFloat(string(pair[0]), 64); err != nil {
		return "", errors.New("invalid Prometheus sample timestamp")
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return "", errors.New("invalid Prometheus sample value")
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return "", nil
	}
	// Samples in the Prometheus API are float64s. Send the numeric value on
	// to the renderer, including when the server used a very long exponent.
	return strconv.FormatFloat(n, 'g', -1, 64), nil
}
