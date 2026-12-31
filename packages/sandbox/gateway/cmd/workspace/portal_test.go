package main

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

func TestResponsesNameTheAuthenticatedUser(t *testing.T) {
	_, _, access := newDeviceServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(ownerHeader, mallory)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"devices":[]}`)
	})

	for _, path := range []string{"/api/options", "/api/workspaces", "/api/workspaces/missing", "/api/devices"} {
		for user, want := range map[string][]string{alice: {alice}, bob: {bob}, mallory: nil} {
			status, header, _ := send(t, access, "GET", path, map[string]string{identityHeader: user}, nil)
			if got := header.Values(ownerHeader); !slices.Equal(got, want) {
				t.Errorf("%s for %s = %d naming %q, want %q", path, user, status, got, want)
			}
		}
	}
}

func TestChangesForAnotherUserAreRefused(t *testing.T) {
	gatewayCalls := 0
	srv, fake, access := newDeviceServer(t, func(w http.ResponseWriter, _ *http.Request) {
		gatewayCalls++
		w.WriteHeader(http.StatusNoContent)
	})
	key := newUserKey(t).public
	path := "/api/workspaces/" + mustCreate(t, srv.publicHandler(), alice, "app", key)["id"].(string)
	launch := fmt.Sprintf(`{"name":"new","profile":"coding","publicKeys":[%q],"tools":[]}`, key)

	before := fmt.Sprint(fake.objects)
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/workspaces", launch},
		{"PUT", path + "/keys", fmt.Sprintf(`{"publicKeys":[%q]}`, newUserKey(t).public)},
		{"PUT", path + "/tools", `{"tools":["blender"]}`},
		{"POST", path + "/suspend", ""},
		{"POST", path + "/resume", ""},
		{"DELETE", path, ""},
		{"PUT", "/api/devices/" + aliceCPU, `{"pooled":true,"costPerHour":0}`},
		{"DELETE", "/api/devices/" + aliceCPU, ""},
		{"PUT", "/api/devices/" + aliceCPU + "/rental-preview", `{"maxSlots":0,"pricePerHour":100}`},
		{"DELETE", "/api/devices/" + aliceCPU + "/rental-preview", ""},
	} {
		for _, expected := range []string{bob, ""} {
			headers := map[string]string{"Content-Type": "application/json", ownerHeader: expected}
			status, header, body := send(t, access, tc.method, tc.path, headers, strings.NewReader(tc.body))
			if status != http.StatusPreconditionFailed || header.Get(ownerHeader) != alice {
				t.Errorf("%s %s expecting %q = %d %s naming %q, want 412 naming alice", tc.method, tc.path, expected, status, body, header.Get(ownerHeader))
			}
		}
	}
	if after := fmt.Sprint(fake.objects); after != before || gatewayCalls != 0 {
		t.Fatalf("refused changes reached the cluster or the gateway (%d calls)", gatewayCalls)
	}

	headers := map[string]string{"Content-Type": "application/json", identityHeader: mallory, ownerHeader: alice}
	if status, _, _ := send(t, access, "POST", "/api/workspaces", headers, strings.NewReader(launch)); status != http.StatusForbidden {
		t.Errorf("an uninvited user naming alice = %d, want 403", status)
	}
	headers = map[string]string{"Content-Type": "application/json", ownerHeader: alice}
	if status, _, body := send(t, access, "POST", "/api/workspaces", headers, strings.NewReader(launch)); status != http.StatusCreated {
		t.Errorf("alice expecting alice = %d %s, want 201", status, body)
	}
}
