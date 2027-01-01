package main

import (
	"embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"path"
	"slices"
	"strings"
)

const (
	identityHeader  = "Tailscale-User-Login"
	funnelHeader    = "Tailscale-Funnel-Request"
	ownerHeader     = "Workspace-Owner"
	maxRequestBytes = 64 << 10
)

//go:embed portal
var portalFiles embed.FS

type httpError struct {
	code int
	msg  string
}

func (err httpError) Error() string { return err.msg }

type apiHandler func(r *http.Request, owner string) (int, any, error)

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.MarshalWrite(w, body); err != nil {
		log.Printf("workspace-access: write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, err error) {
	var public httpError
	if !errors.As(err, &public) {
		log.Printf("workspace-access: %v", err)
		public = httpError{http.StatusBadGateway, "the cluster request failed; try again or check the workspace-access logs"}
	}
	writeJSON(w, public.code, map[string]string{"error": public.msg})
}

func readJSON(r *http.Request, target any) error {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		return httpError{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
	}
	if err := json.UnmarshalRead(http.MaxBytesReader(nil, r.Body, maxRequestBytes), target, json.RejectUnknownMembers(true)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return httpError{http.StatusRequestEntityTooLarge, "payload exceeds maximum size"}
		}
		return httpError{http.StatusBadRequest, "the request body must be a JSON object with only the documented fields and types"}
	}
	return nil
}

func (handler apiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	owner := r.Header.Get(identityHeader)
	status, body, err := handler(r, owner)
	if r.Method != http.MethodGet {
		log.Printf("workspace-access: %s %q by %s: status=%d err=%v", r.Method, r.URL.Path, owner, status, err) // #nosec G706 -- the path is quoted and the owner is an allowlisted login
	}
	switch {
	case err != nil:
		writeError(w, err)
	case body == nil:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, body)
	}
}

func (srv *server) publicHandler() http.Handler {
	portal, err := fs.Sub(portalFiles, "portal")
	if err != nil {
		panic(err)
	}

	mux := http.NewServeMux()
	files := http.FileServerFS(portal)
	mux.Handle("GET /{$}", files)
	mux.Handle("GET /{asset}", files)
	mux.Handle("GET /api/options", apiHandler(srv.handleOptions))
	mux.Handle("GET /api/workspaces", apiHandler(srv.handleList))
	mux.Handle("POST /api/workspaces", apiHandler(srv.handleCreate))
	mux.Handle("GET /api/workspaces/{id}", apiHandler(srv.handleGet))
	mux.Handle("DELETE /api/workspaces/{id}", apiHandler(srv.handleDelete))
	mux.Handle("PUT /api/workspaces/{id}/keys", apiHandler(srv.handleKeys))
	mux.Handle("PUT /api/workspaces/{id}/tools", apiHandler(srv.handleTools))
	mux.Handle("POST /api/workspaces/{id}/suspend", srv.handleMode("Suspended"))
	mux.Handle("POST /api/workspaces/{id}/resume", srv.handleMode("Running"))
	mux.HandleFunc("GET /api/downloads/{filename}", srv.handleRunnerDownload)
	for _, route := range gatewayRoutes {
		mux.Handle(route.pattern, srv.proxyToGateway(route))
	}

	crossOrigin := http.NewCrossOriginProtection()
	crossOrigin.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, httpError{http.StatusForbidden, "cross-origin request refused"})
	}))
	protected := crossOrigin.Handler(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")

		users := r.Header.Values(identityHeader)
		switch {
		case r.Host != srv.host:
			writeError(w, httpError{http.StatusMisdirectedRequest, "unexpected Host header"})
		case len(users) != 1 || r.Header.Get(funnelHeader) != "":
			writeError(w, httpError{http.StatusUnauthorized, "a Tailscale user identity is required"})
		case !slices.Contains(srv.users, users[0]):
			writeError(w, httpError{http.StatusForbidden, "this Tailscale user is not invited"})
		case path.Clean(r.URL.Path) != r.URL.Path:
			writeError(w, httpError{http.StatusBadRequest, "invalid path"})
		default:
			w.Header().Set(ownerHeader, users[0])
			// NOTE: the portal sends the user it shows, which can only refuse a request, never grant one.
			if expected := r.Header.Values(ownerHeader); len(expected) > 0 && !slices.Equal(expected, users) {
				writeError(w, httpError{http.StatusPreconditionFailed, "another user signed in, so nothing was changed; reload the page"})
				return
			}
			protected.ServeHTTP(w, r)
		}
	})
}

// relayHandler answers sshd's AuthorizedKeysCommand. A key held by more than one owner grants nothing.
// NOTE: ssh offers the relay whichever key it likes, so any key opens all its owner's workspaces; each checks its own keys.
func (srv *server) relayHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /authorized-keys", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("users") != srv.usersFile {
			writeError(w, httpError{http.StatusConflict, "the relay runs with another user list"})
			return
		}
		items, err := srv.listSandboxes(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}

		fingerprint, owner, line := query.Get("fingerprint"), "", ""
		for _, item := range items {
			for _, key := range item.publicKeys() {
				if key.Fingerprint != fingerprint {
					continue
				}
				keyOwner := item.Metadata.Annotations[annotationOwner]
				if !slices.Contains(srv.users, keyOwner) || (owner != "" && owner != keyOwner) {
					writeError(w, httpError{http.StatusForbidden, "key is not usable"})
					return
				}
				owner, line = keyOwner, key.line
			}
		}
		if owner == "" {
			writeError(w, httpError{http.StatusNotFound, "unknown key"})
			return
		}
		options := []string{"restrict", "port-forwarding"}
		for _, item := range items {
			if item.Metadata.Annotations[annotationOwner] == owner {
				options = append(options, fmt.Sprintf(`permitopen="%s:%d"`, item.address(), sshPort))
			}
		}
		_, _ = fmt.Fprintf(w, "%s %s\n", strings.Join(options, ","), line)
	})
	return mux
}
