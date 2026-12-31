package main

import (
	"context"
	"log"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	log.SetPrefix("compute-mcp: ")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	if err := newServer().Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}
