package main

import (
	"mime"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPortalIsServedOnlyToInvitedUsers(t *testing.T) {
	srv, _ := newTestServer(t)
	handler := srv.publicHandler()

	for path, contentType := range map[string]string{
		"/":           "text/html",
		"/portal.css": "text/css",
		"/portal.js":  "text/javascript",
		"/icon.svg":   "image/svg+xml",
	} {
		for user, want := range map[string]int{alice: http.StatusOK, mallory: http.StatusForbidden} {
			req := httptest.NewRequest("GET", path, nil)
			req.Host = testHost
			req.Header.Set(identityHeader, user)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			if recorder.Code != want {
				t.Errorf("%s for %s = %d, want %d", path, user, recorder.Code, want)
			}
			if got, _, _ := mime.ParseMediaType(recorder.Header().Get("Content-Type")); user == alice && got != contentType {
				t.Errorf("%s Content-Type = %q, want %q", path, got, contentType)
			}
		}
	}
}

func TestPortalDoesNotShadowAPIRoutes(t *testing.T) {
	srv, _ := newTestServer(t)
	handler := srv.publicHandler()

	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{"GET", "/api/workspaces/missing/suspend", http.StatusMethodNotAllowed},
		{"POST", "/api/missing", http.StatusNotFound},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = testHost
		req.Header.Set(identityHeader, alice)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, recorder.Code, tc.want)
		}
	}
}
