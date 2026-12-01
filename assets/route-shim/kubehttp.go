package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// The in-cluster wiring every pod carries.
const (
	tokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	caFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// apiClient is the controller's whole Kubernetes client: one base URL,
// one bearer token, one CA pool. It speaks the verbs the reconcile
// needs and knows nothing else.
type apiClient struct {
	base   string
	token  string
	client *http.Client
}

// inClusterClient builds the client from the pod's service-account
// wiring: the apiserver's address from the environment, the token and
// CA from the projected Secret mount.
func inClusterClient(timeout time.Duration) (*apiClient, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST or KUBERNETES_SERVICE_PORT is not set: this binary must run as an in-cluster pod")
	}
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading the service-account token: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading the cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("the cluster CA at %s carries no certificate", caFile)
	}
	return newClient("https://"+host+":"+port, string(token), pool, timeout), nil
}

// newClient is the constructor the tests drive against a plain HTTP
// fake: a nil pool means plain HTTP with no TLS.
func newClient(base, token string, pool *x509.CertPool, timeout time.Duration) *apiClient {
	transport := &http.Transport{}
	if pool != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &apiClient{
		base:  strings.TrimSuffix(base, "/"),
		token: token,
		client: &http.Client{
			Transport: transport,
			Timeout:   timeout,
		},
	}
}

// apiError is one apiserver answer outside the 2xx range, carrying the
// Status message the apiserver sent.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("the apiserver answered %d", e.status)
	}
	return fmt.Sprintf("the apiserver answered %d: %s", e.status, e.message)
}

func isNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == http.StatusNotFound
}

func isConflict(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == http.StatusConflict
}

// do performs one request. body may be nil; the answer's bytes come
// back whole — the objects this controller reads are small.
func (c *apiClient) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading the apiserver's answer to %s %s: %w", method, path, err)
	}
	if len(answer) > maxResponseBytes {
		return nil, fmt.Errorf("the apiserver's answer to %s %s exceeds %d bytes", method, path, maxResponseBytes)
	}
	if resp.StatusCode/100 != 2 {
		return nil, &apiError{status: resp.StatusCode, message: statusMessage(answer)}
	}
	return answer, nil
}

// maxResponseBytes bounds every response: the objects the controller
// reads are Routes and Services, never megabytes.
const maxResponseBytes = 4 << 20

// statusMessage extracts the Status object's message from an error
// answer, when the apiserver sent one.
func statusMessage(body []byte) string {
	var status struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &status); err == nil && status.Message != "" {
		return status.Message
	}
	if len(body) > 256 {
		body = body[:256]
	}
	return strings.TrimSpace(string(body))
}
