package mcphttp

import (
	"context"
	"io"
	"net"
	"net/http"
	"time"
)

type transport struct {
	token  string
	worker bool
	http.Transport
}

func NewClient(token string, worker bool) *http.Client {
	return &http.Client{
		Transport: &transport{token: token, worker: worker, Transport: http.Transport{
			DialContext:     (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			IdleConnTimeout: time.Minute,
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (t *transport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+t.token)
	if t.worker {
		request.Header.Set("X-Ardia-Worker", "1")
	}
	if request.Method != http.MethodDelete {
		return t.Transport.RoundTrip(request)
	}

	// The SDK's five-second DELETE deadline is shorter than browser shutdown.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), 30*time.Second)
	response, err := t.Transport.RoundTrip(request.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	response.Body = &deleteBody{response.Body, cancel}
	return response, nil
}

type deleteBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *deleteBody) Close() error {
	defer body.cancel()
	return body.ReadCloser.Close()
}
