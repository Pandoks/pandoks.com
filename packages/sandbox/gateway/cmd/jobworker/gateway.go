package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"
)

const (
	dialTimeout     = 5 * time.Second
	transferTimeout = 10 * time.Minute
	maxRetryDelay   = 2 * time.Minute
)

type refusedError struct{ error }

func (p pod) newClient() (*http.Client, error) {
	ca, err := os.ReadFile(p.path(caFile))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot load the internal CA")
	}
	return &http.Client{
		// NOTE: the default transport would send the token to a proxy named in the environment.
		Transport: &http.Transport{
			DialContext:     (&net.Dialer{Timeout: dialTimeout}).DialContext,
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       transferTimeout,
	}, nil
}

func (p pod) fetch() error {
	return p.call(http.MethodGet, "/input", nil, nil, func(body io.Reader) error {
		archive, err := os.Create(p.path(archiveFile))
		if err != nil {
			return err
		}
		written, err := io.Copy(archive, io.LimitReader(body, maxFileBytes+1))
		if written > maxFileBytes {
			err = refusedError{errors.New("the input is larger than 256 MiB")}
		}
		return errors.Join(err, archive.Close())
	})
}

func (p pod) publish() (int, error) {
	report, err := openRegular(p.path(reportFile), maxLogBytes+len("255\n"))
	if err != nil {
		return 0, err
	}
	data, err := io.ReadAll(report)
	if err != nil {
		return 0, err
	}
	code, logs, _ := bytes.Cut(data, []byte("\n"))
	status, err := strconv.ParseUint(string(code), 10, 8)
	if err != nil {
		return 0, fmt.Errorf("read exit status: %w", err)
	}

	output := io.NewSectionReader(bytes.NewReader(nil), 0, 0)
	if status == 0 {
		found, err := openRegular(p.path("workspace", outputFile), maxFileBytes)
		if err == nil {
			output = found
		} else if !errors.Is(err, fs.ErrNotExist) {
			tail := tailBuffer{logs}
			_, _ = fmt.Fprintf(&tail, "jobworker: unusable output: %v\n", err)
			status, logs = statusUnusable, tail.data
		}
	}

	err = p.call(http.MethodPut, "/logs", http.Header{
		"Content-Type":        {"text/plain"},
		"X-Compute-Exit-Code": {strconv.FormatUint(status, 10)},
	}, io.NewSectionReader(bytes.NewReader(logs), 0, int64(len(logs))), nil)
	if err == nil && status == 0 {
		err = p.call(http.MethodPut, "/output", http.Header{"Content-Type": {"application/octet-stream"}}, output, nil)
	}
	return int(status), err
}

// openRegular checks before opening, which acts on a pipe or device. Nothing can swap the file, because the job has ended.
func openRegular(name string, limit int) (*io.SectionReader, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- fixed paths
	if err != nil {
		return nil, err
	}
	return io.NewSectionReader(file, 0, info.Size()), nil
}

// call retries because a cold pod starts before its NetworkPolicy applies and the gateway restarts in place.
func (p pod) call(method, path string, header http.Header, body *io.SectionReader, receive func(io.Reader) error) error {
	for delay := time.Second; ; delay *= 2 {
		err := p.callOnce(method, path, header, body, receive)
		var refused refusedError
		if err == nil || errors.As(err, &refused) || delay > maxRetryDelay {
			return err
		}
		log.Printf("%v (retrying in %s)", err, delay)
		time.Sleep(delay)
	}
}

func (p pod) callOnce(method, path string, header http.Header, body *io.SectionReader, receive func(io.Reader) error) error {
	token, err := os.ReadFile(p.path(tokenFile))
	if err != nil {
		return err
	}
	client, err := p.newClient()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, p.gatewayURL+path, http.NoBody)
	if err != nil {
		return err
	}
	if body != nil && body.Size() > 0 {
		req.Body = io.NopCloser(io.NewSectionReader(body, 0, body.Size()))
		req.ContentLength = body.Size()
	}
	if header != nil {
		req.Header = header.Clone()
	}
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		err := fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(message))
		if resp.StatusCode < 500 {
			return refusedError{err}
		}
		return err
	}
	if receive == nil {
		return nil
	}
	return receive(resp.Body)
}
