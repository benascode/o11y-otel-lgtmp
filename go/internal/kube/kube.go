// Package kube is a minimal in-cluster Kubernetes client for ConfigMaps
// in the pod's own namespace (service account token and CA).
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Client accesses ConfigMaps of one namespace.
type Client struct {
	Base      string
	Token     string
	Namespace string
	HTTP      *http.Client
}

// InCluster builds a client from the pod's service account.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a cluster (KUBERNETES_SERVICE_HOST/PORT unset)")
	}
	token, err := os.ReadFile(saDir + "/token")
	if err != nil {
		return nil, err
	}
	ns, err := os.ReadFile(saDir + "/namespace")
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in " + saDir + "/ca.crt")
	}
	return &Client{
		Base:      "https://" + net.JoinHostPort(host, port),
		Token:     strings.TrimSpace(string(token)),
		Namespace: strings.TrimSpace(string(ns)),
		HTTP: &http.Client{
			Timeout:   15 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

// ConfigMap is the part of a ConfigMap this package uses.
type ConfigMap struct {
	Data map[string]string `json:"data"`
}

// ErrNotFound is returned for a 404.
var ErrNotFound = errors.New("not found")

func (c *Client) do(ctx context.Context, method, name, contentType string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/configmaps/%s", c.Base, c.Namespace, name)
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("%s configmaps/%s: HTTP %d: %s", method, name, resp.StatusCode, b)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// GetConfigMap returns a ConfigMap, ErrNotFound if it does not exist.
func (c *Client) GetConfigMap(ctx context.Context, name string) (*ConfigMap, error) {
	var cm ConfigMap
	if err := c.do(ctx, http.MethodGet, name, "", nil, &cm); err != nil {
		return nil, err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	return &cm, nil
}

// PatchConfigMapData merge-patches data keys of a ConfigMap.
func (c *Client) PatchConfigMapData(ctx context.Context, name string, data map[string]string) error {
	return c.do(ctx, http.MethodPatch, name, "application/merge-patch+json", map[string]any{"data": data}, nil)
}
