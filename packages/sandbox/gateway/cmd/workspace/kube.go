package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	kubeCallTimeout     = 15 * time.Second
	maxAPIResponseBytes = 8 << 20
	listPageSize        = "50"
)

type statusError struct {
	code    int
	message string
}

func (err statusError) Error() string {
	return fmt.Sprintf("Kubernetes API status %d: %s", err.code, err.message)
}

func isNotFound(err error) bool {
	var status statusError
	return errors.As(err, &status) && status.code == http.StatusNotFound
}

func isConflict(err error) bool {
	var status statusError
	return errors.As(err, &status) && status.code == http.StatusConflict
}

type kubeClient struct {
	baseURL     string
	credentials *os.Root
	client      http.Client
}

func newKubeClient(baseURL, credentialsDir string) (*kubeClient, error) {
	credentials, err := os.OpenRoot(credentialsDir)
	if err != nil {
		return nil, err
	}
	ca, err := credentials.ReadFile("ca.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot load Kubernetes CA")
	}
	return &kubeClient{
		baseURL:     baseURL,
		credentials: credentials,
		client: http.Client{
			Timeout:   kubeCallTimeout,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

func (kube *kubeClient) do(ctx context.Context, method, path string, input, output any) error {
	token, err := kube.credentials.ReadFile("token")
	if err != nil {
		return err
	}

	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, kube.baseURL+path, body) // #nosec G704 -- baseURL is fixed to the Kubernetes API and paths hold only constants and server-generated names
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	} else {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := kube.client.Do(req) // #nosec G704 -- see the request above
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	limited := io.LimitReader(resp.Body, maxAPIResponseBytes)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.UnmarshalRead(limited, &status)
		return statusError{resp.StatusCode, status.Message}
	}
	if output == nil {
		return nil
	}
	return json.UnmarshalRead(limited, output)
}

func listManaged[T any](ctx context.Context, kube *kubeClient, path string) ([]T, error) {
	query := url.Values{"labelSelector": {labelManagedBy + "=" + managerName}, "limit": {listPageSize}}
	var items []T
	for {
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []T `json:"items"`
		}
		if err := kube.do(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		if page.Metadata.Continue == "" {
			return items, nil
		}
		query.Set("continue", page.Metadata.Continue)
	}
}
