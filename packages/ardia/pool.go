package main

import (
	"ardia/internal/mcphttp"
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func remotePool(addresses []string, token string) func(context.Context) (*mcp.ClientSession, func(), error) {
	client := mcphttp.NewClient(token, true)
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
