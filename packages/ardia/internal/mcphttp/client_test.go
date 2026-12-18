package mcphttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
