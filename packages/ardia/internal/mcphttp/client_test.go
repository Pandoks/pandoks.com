package mcphttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientRejectsRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Ardia-Worker") != "" {
			t.Error("agent requested a worker reservation")
		}
		if r.URL.Path == "/mcp" {
			http.Redirect(w, r, "/other", http.StatusFound)
		}
	}))
	defer server.Close()
	response, err := NewClient("secret", false).Get(server.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusFound {
		t.Errorf("followed an MCP redirect, got %d", response.StatusCode)
	}
}

func TestDeleteResponseBody(t *testing.T) {
	send := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.(http.Flusher).Flush()
		select {
		case <-send:
			_, _ = io.WriteString(w, "invalid session")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	request, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := NewClient("secret", false).Do(request)
	close(send)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "invalid session" {
		t.Fatalf("lost DELETE response body: %q, %v", body, err)
	}
}
