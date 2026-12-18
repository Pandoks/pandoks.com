package main

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type workerTransport struct {
	token string
	base  http.Transport
}

func (w *workerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	if request.Method == http.MethodDelete {
		// The SDK's five-second DELETE deadline is shorter than a worker's shutdown.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	request = request.Clone(ctx)
	request.Header.Set("Authorization", "Bearer "+w.token)
	request.Header.Set("X-Ardia-Worker", "1")
	return w.base.RoundTrip(request)
}

func remotePool(addresses []string, token string) func(context.Context) (*mcp.ClientSession, func(), error) {
	client := &http.Client{
		Transport: &workerTransport{token: token, base: http.Transport{
			DialContext:     (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			IdleConnTimeout: time.Minute,
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	free := make(chan string, len(addresses))
	for _, address := range addresses {
		free <- "http://" + address + "/mcp"
	}

	return func(ctx context.Context) (*mcp.ClientSession, func(), error) {
		// Select a live worker before dispatch. Never replay a browser action.
		for range len(free) {
			select {
			case endpoint := <-free:
				startup, cancel := context.WithTimeout(ctx, 3*time.Second)
				session, err := connect(startup, &mcp.StreamableClientTransport{
					Endpoint:             endpoint,
					HTTPClient:           client,
					DisableStandaloneSSE: true,
					MaxRetries:           -1,
				})
				cancel()
				if err == nil {
					return session, func() { free <- endpoint }, nil
				}
				free <- endpoint
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
			default:
				return nil, nil, errBusy
			}
		}
		return nil, nil, errBusy
	}
}
