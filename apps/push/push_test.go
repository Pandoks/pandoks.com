package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type providerRequest struct {
	at            time.Time
	environment   string
	authorization string
	topic         string
	pushType      string
	priority      string
	body          map[string]any
}

// fakeProvider speaks the APNs and FCM HTTP/2 wire formats over TLS. Tokens starting with "gone-"
// are unregistered, "invalid-" are malformed FCM tokens, "busy-" are throttled on their first
// request, "reset-" have their first APNs request's stream reset, "later-" FCM tokens are told to
// retry at an HTTP date an hour away, "slow-", "stuck-", and "burst-" block their first request
// until releaseSlow, releaseStuck, and releaseBurst are closed, "late-gone-" blocks its first
// request until release is closed and is then unregistered, and "sandbox-" are valid only on the
// sandbox APNs host while every other APNs token is valid only on production.
type fakeProvider struct {
	mutex            sync.Mutex
	requests         map[string][]providerRequest
	oauthTokenIssued int
	release          chan struct{}
	releaseSlow      chan struct{}
	releaseStuck     chan struct{}
	releaseBurst     chan struct{}
}

func (provider *fakeProvider) serve(t *testing.T, apnsPublicKey *ecdsa.PublicKey, environment string) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /3/device/{token}", func(writer http.ResponseWriter, request *http.Request) {
		if !validProviderToken(strings.TrimPrefix(request.Header.Get("authorization"), "bearer "), apnsPublicKey) {
			writer.WriteHeader(http.StatusForbidden)
			_, _ = writer.Write([]byte(`{"reason":"InvalidProviderToken"}`))
			return
		}
		token := request.PathValue("token")
		attempt := provider.record(token, request, providerRequest{
			environment:   environment,
			authorization: request.Header.Get("authorization"),
			topic:         request.Header.Get("apns-topic"),
			pushType:      request.Header.Get("apns-push-type"),
			priority:      request.Header.Get("apns-priority"),
		})
		writer.Header().Set("apns-id", "00000000-0000-0000-0000-00000000000"+strconv.Itoa(attempt%10))
		switch {
		case strings.HasPrefix(token, "sandbox-") != (environment == "sandbox"):
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"reason":"BadDeviceToken"}`))
		case strings.HasPrefix(token, "gone-"):
			writer.WriteHeader(http.StatusGone)
			_, _ = writer.Write([]byte(`{"reason":"Unregistered","timestamp":1700000000000}`))
		case strings.HasPrefix(token, "busy-") && attempt == 1:
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = writer.Write([]byte(`{"reason":"TooManyRequests"}`))
		case strings.HasPrefix(token, "reset-") && attempt == 1:
			panic(http.ErrAbortHandler)
		case strings.HasPrefix(token, "late-gone-") && attempt == 1:
			<-provider.release
			writer.WriteHeader(http.StatusGone)
			_, _ = writer.Write([]byte(`{"reason":"Unregistered","timestamp":1700000000000}`))
		case strings.HasPrefix(token, "slow-") && attempt == 1:
			<-provider.releaseSlow
		case strings.HasPrefix(token, "stuck-") && attempt == 1:
			<-provider.releaseStuck
		case strings.HasPrefix(token, "burst-") && attempt == 1:
			<-provider.releaseBurst
		}
	})
	mux.HandleFunc("POST /token", func(writer http.ResponseWriter, _ *http.Request) {
		provider.mutex.Lock()
		provider.oauthTokenIssued++
		provider.mutex.Unlock()
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"access_token":"fake-access-token","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("POST /v1/projects/test-project/messages:send", func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("authorization") != "Bearer fake-access-token" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(request.Body).Decode(&body)
		token := body["message"].(map[string]any)["token"].(string)
		attempt := provider.record(token, request, providerRequest{body: body})
		switch {
		case strings.HasPrefix(token, "gone-"):
			writer.WriteHeader(http.StatusNotFound)
			_, _ = writer.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`))
		case strings.HasPrefix(token, "invalid-"):
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"INVALID_ARGUMENT"}]}}`))
		case strings.HasPrefix(token, "busy-") && attempt == 1:
			writer.Header().Set("retry-after", "1")
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE"}}`))
		case strings.HasPrefix(token, "later-"):
			writer.Header().Set("retry-after", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE"}}`))
		case strings.HasPrefix(token, "slow-retry-") && attempt == 1:
			writer.Header().Set("retry-after", "120")
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE"}}`))
		default:
			_, _ = writer.Write([]byte(`{"name":"projects/test-project/messages/` + strconv.Itoa(attempt) + `"}`))
		}
	})

	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func (provider *fakeProvider) record(token string, request *http.Request, providerRequest providerRequest) int {
	if request.ProtoMajor != 2 {
		panic("provider request did not use HTTP/2")
	}
	if providerRequest.body == nil {
		_ = json.NewDecoder(request.Body).Decode(&providerRequest.body)
	}
	providerRequest.at = time.Now()
	provider.mutex.Lock()
	defer provider.mutex.Unlock()
	provider.requests[token] = append(provider.requests[token], providerRequest)
	return len(provider.requests[token])
}

func (provider *fakeProvider) requestsFor(token string) []providerRequest {
	provider.mutex.Lock()
	defer provider.mutex.Unlock()
	return provider.requests[token]
}

func validProviderToken(token string, publicKey *ecdsa.PublicKey) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	var decodedHeader, decodedClaims map[string]any
	if json.Unmarshal(header, &decodedHeader) != nil || json.Unmarshal(claims, &decodedClaims) != nil || len(signature) != 64 {
		return false
	}
	issuedAt, _ := decodedClaims["iat"].(float64)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return decodedHeader["alg"] == "ES256" && decodedHeader["kid"] == "TESTKEYID1" && decodedClaims["iss"] == "TESTTEAMID" &&
		time.Since(time.Unix(int64(issuedAt), 0)) < time.Hour &&
		ecdsa.Verify(publicKey, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]))
}

func waitFor(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockedBuffer collects logs written from every goroutine.
type lockedBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (logs *lockedBuffer) Write(line []byte) (int, error) {
	logs.mutex.Lock()
	defer logs.mutex.Unlock()
	return logs.buffer.Write(line)
}

func (logs *lockedBuffer) String() string {
	logs.mutex.Lock()
	defer logs.mutex.Unlock()
	return logs.buffer.String()
}

func startService(t *testing.T) (string, context.CancelFunc) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- run(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	api := "http://" + listener.Addr().String()
	waitFor(t, "the API to start", func() bool {
		response, err := http.Get(api + "/healthz")
		if err == nil {
			_ = response.Body.Close()
		}
		return err == nil
	})
	return api, cancel
}

// TestPush runs the service against real Postgres (PG* env).
func TestPush(t *testing.T) {
	apnsKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	apnsKeyDER, _ := x509.MarshalPKCS8PrivateKey(apnsKey)
	fcmKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	fcmKeyDER, _ := x509.MarshalPKCS8PrivateKey(fcmKey)
	provider := &fakeProvider{requests: map[string][]providerRequest{}, release: make(chan struct{}), releaseSlow: make(chan struct{}), releaseStuck: make(chan struct{}), releaseBurst: make(chan struct{})}
	production := provider.serve(t, &apnsKey.PublicKey, "production")
	sandbox := provider.serve(t, &apnsKey.PublicKey, "sandbox")
	trustedCertificates := x509.NewCertPool()
	trustedCertificates.AddCert(production.Certificate())
	// NOTE: run clones the default transport, so it trusts the fake providers' certificate
	http.DefaultTransport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: trustedCertificates, MinVersion: tls.VersionTLS12}

	serviceAccount, _ := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "test-project",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: fcmKeyDER})),
		"client_email": "push@test-project.iam.gserviceaccount.com",
		"token_uri":    production.URL + "/token",
	})
	t.Setenv("APNS_PRODUCTION_URL", production.URL)
	t.Setenv("APNS_SANDBOX_URL", sandbox.URL)
	t.Setenv("APNS_KEY_ID", "TESTKEYID1")
	t.Setenv("APNS_TEAM_ID", "TESTTEAMID")
	t.Setenv("APNS_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: apnsKeyDER})))
	t.Setenv("FCM_URL", production.URL)
	t.Setenv("FCM_SERVICE_ACCOUNT", string(serviceAccount))

	ctx := context.Background()
	if err := migrate(ctx); err != nil {
		t.Fatal(err)
	}
	database, err := pgxpool.New(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	api, stopService := startService(t)

	// Unique per run so reruns against the same database don't see old devices
	app := "com.pandoks.test" + strconv.FormatInt(time.Now().UnixNano(), 36)
	call := func(method, path string, body any) (int, string) {
		t.Helper()
		encoded, _ := json.Marshal(body)
		request, _ := http.NewRequest(method, api+path, bytes.NewReader(encoded))
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		var responseBody bytes.Buffer
		_, _ = responseBody.ReadFrom(response.Body)
		return response.StatusCode, responseBody.String()
	}
	register := func(token, platform, environment, kind, userID string) {
		t.Helper()
		status, body := call(http.MethodPut, "/devices/"+token+app, map[string]string{
			"platform": platform, "apns_environment": environment, "kind": kind, "app": app, "user_id": userID,
		})
		if status != http.StatusNoContent {
			t.Fatalf("register %s: %d %s", token, status, body)
		}
	}
	send := func(notification map[string]any) string {
		t.Helper()
		notification["app"] = app
		status, body := call(http.MethodPost, "/notifications", notification)
		if status != http.StatusCreated {
			t.Fatalf("send: %d %s", status, body)
		}
		var created struct{ ID string }
		_ = json.Unmarshal([]byte(body), &created)
		return created.ID
	}
	alert := func(recipients map[string]any) map[string]any {
		recipients["push_type"] = "alert"
		recipients["apns"] = map[string]any{"aps": map[string]any{"alert": "hi"}}
		recipients["fcm"] = map[string]any{"notification": map[string]any{"title": "hi"}}
		return recipients
	}
	// NOTE: one more user than a job holds makes a fan-out of two jobs
	fanOut := func(userID string) []string {
		userIDs := []string{userID}
		for filler := range recipientsPerJob {
			userIDs = append(userIDs, fmt.Sprintf("user-none-%d", filler))
		}
		return userIDs
	}
	deviceExists := func(token string) bool {
		var exists bool
		if err := database.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM push_devices WHERE token = $1)`, token+app).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		return exists
	}
	jobsLeft := func(notificationID string) int {
		var count int
		if err := database.QueryRow(ctx, `SELECT count(*) FROM push_jobs WHERE notification_id = $1`, notificationID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	sentTo := func(token string) []providerRequest { return provider.requestsFor(token + app) }

	t.Run("rejects devices without a kind or with the wrong APNs environment", func(t *testing.T) {
		for _, device := range []map[string]string{
			{"platform": "ios", "apns_environment": "production", "app": app, "user_id": "user-0"},
			{"platform": "ios", "kind": "device", "app": app, "user_id": "user-0"},
			{"platform": "android", "apns_environment": "sandbox", "kind": "device", "app": app, "user_id": "user-0"},
		} {
			if status, body := call(http.MethodPut, "/devices/rejected-"+app, device); status != http.StatusBadRequest {
				t.Errorf("register %v: %d %s", device, status, body)
			}
		}
	})

	t.Run("rejects notifications to both user_ids and tokens, or to an empty one", func(t *testing.T) {
		for _, recipients := range []map[string]any{
			{"user_ids": []string{"user-0"}, "tokens": []string{"token-0"}},
			{"user_ids": []string{""}},
			{"tokens": []string{"token-0", ""}},
		} {
			recipients["app"] = app
			if status, body := call(http.MethodPost, "/notifications", alert(recipients)); status != http.StatusBadRequest {
				t.Errorf("send to %v: %d %s", recipients, status, body)
			}
		}
	})

	t.Run("fans out to every device of the users and removes unregistered tokens", func(t *testing.T) {
		register("ios-", "ios", "production", "device", "user-1")
		register("android-", "android", "", "device", "user-1")
		register("live-", "ios", "production", "liveactivity", "user-1")
		register("gone-ios-", "ios", "production", "device", "user-2")
		register("gone-android-", "android", "", "device", "user-2")
		register("invalid-android-", "android", "", "device", "user-2")
		send(alert(map[string]any{"user_ids": []string{"user-1", "user-2"}}))

		waitFor(t, "unregistered tokens to be removed", func() bool {
			return !deviceExists("gone-ios-") && !deviceExists("gone-android-") && !deviceExists("invalid-android-")
		})
		waitFor(t, "delivery", func() bool { return len(sentTo("ios-")) == 1 && len(sentTo("android-")) == 1 })
		apns := sentTo("ios-")[0]
		if apns.environment != "production" || apns.topic != app || apns.pushType != "alert" || apns.priority != "10" ||
			apns.body["aps"].(map[string]any)["alert"] != "hi" {
			t.Errorf("unexpected APNs request %+v", apns)
		}
		message := sentTo("android-")[0].body["message"].(map[string]any)
		if message["token"] != "android-"+app || message["notification"].(map[string]any)["title"] != "hi" {
			t.Errorf("unexpected FCM message %+v", message)
		}
		if len(sentTo("live-")) != 0 || !deviceExists("ios-") || !deviceExists("android-") {
			t.Error("alert reached a live activity token or removed a registered device")
		}
	})

	t.Run("keeps FCM tokens rejected as invalid when no token proved the message valid", func(t *testing.T) {
		register("invalid-only-", "android", "", "device", "user-3")
		id := send(alert(map[string]any{"user_ids": []string{"user-3"}}))
		waitFor(t, "the job to finish", func() bool { return jobsLeft(id) == 0 })
		if len(sentTo("invalid-only-")) != 1 || !deviceExists("invalid-only-") {
			t.Error("removed an FCM token that may have failed because of the message")
		}
	})

	t.Run("sends iOS tokens to the APNs host of their environment", func(t *testing.T) {
		register("sandbox-ios-", "ios", "sandbox", "device", "user-4")
		register("sandbox-registered-as-production-", "ios", "production", "device", "user-4")
		send(alert(map[string]any{"user_ids": []string{"user-4"}}))

		waitFor(t, "the misregistered token to be removed", func() bool { return !deviceExists("sandbox-registered-as-production-") })
		waitFor(t, "sandbox delivery", func() bool { return len(sentTo("sandbox-ios-")) == 1 })
		if request := sentTo("sandbox-ios-")[0]; request.environment != "sandbox" || !deviceExists("sandbox-ios-") {
			t.Errorf("sandbox token went to %s or was removed", request.environment)
		}
		if request := sentTo("sandbox-registered-as-production-")[0]; request.environment != "production" {
			t.Errorf("production token went to %s", request.environment)
		}
	})

	t.Run("sends live activities to the liveactivity topic", func(t *testing.T) {
		send(map[string]any{
			"push_type": "liveactivity", "user_ids": []string{"user-1"},
			"apns": map[string]any{"aps": map[string]any{"event": "update", "timestamp": 1, "content-state": map[string]any{}}},
		})
		waitFor(t, "live activity delivery", func() bool { return len(sentTo("live-")) == 1 })
		if request := sentTo("live-")[0]; request.topic != app+".push-type.liveactivity" || request.pushType != "liveactivity" {
			t.Errorf("unexpected live activity request %+v", request)
		}
	})

	t.Run("retries throttled sends no sooner than FCM asks, whatever attempt the caller sets", func(t *testing.T) {
		register("busy-ios-", "ios", "production", "device", "user-5")
		register("busy-android-", "android", "", "device", "user-5")
		send(alert(map[string]any{"user_ids": []string{"user-5"}, "attempt": maxAttempts - 1}))
		waitFor(t, "throttled sends to be retried", func() bool { return len(sentTo("busy-ios-")) == 2 && len(sentTo("busy-android-")) == 2 })
		if requests := sentTo("busy-android-"); requests[1].at.Sub(requests[0].at) < 10*time.Second {
			t.Errorf("retried an FCM 503 after %s, before the 10s Firebase asks for", requests[1].at.Sub(requests[0].at))
		}
	})

	t.Run("retries a job with backoff when its retries fail to requeue", func(t *testing.T) {
		register("busy-requeue-", "ios", "production", "device", "user-16")
		// NOTE: fails the enqueue that requeues this token's retry
		if _, err := database.Exec(ctx, fmt.Sprintf(`ALTER TABLE push_jobs ADD CONSTRAINT fail_requeue CHECK (NOT payload->'tokens' ? '%s') NOT VALID`, "busy-requeue-"+app)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = database.Exec(ctx, `ALTER TABLE push_jobs DROP CONSTRAINT fail_requeue`) })
		id := send(alert(map[string]any{"user_ids": []string{"user-16"}}))
		waitFor(t, "the job to be sent again and finish", func() bool { return len(sentTo("busy-requeue-")) == 2 && jobsLeft(id) == 0 })
		if requests := sentTo("busy-requeue-"); requests[1].at.Sub(requests[0].at) < time.Second {
			t.Errorf("sent the job again after %s, before the queue's 1s backoff", requests[1].at.Sub(requests[0].at))
		}
	})

	t.Run("skips a retry to a token registered to another user meanwhile", func(t *testing.T) {
		register("busy-moved-", "ios", "production", "device", "user-18")
		id := send(alert(map[string]any{"user_ids": []string{"user-18"}}))
		waitFor(t, "the first send", func() bool { return len(sentTo("busy-moved-")) == 1 })
		register("busy-moved-", "ios", "production", "device", "user-19")
		waitFor(t, "the retry to finish", func() bool { return jobsLeft(id) == 0 })
		if requests := len(sentTo("busy-moved-")); requests != 1 {
			t.Errorf("sent user-18's notification to user-19's device: %d requests", requests)
		}
	})

	t.Run("keeps an unregistered token that registered again during the send", func(t *testing.T) {
		register("late-gone-", "ios", "production", "device", "user-23")
		id := send(alert(map[string]any{"user_ids": []string{"user-23"}}))
		waitFor(t, "the send", func() bool { return len(sentTo("late-gone-")) == 1 })
		register("late-gone-", "ios", "production", "device", "user-23")
		close(provider.release)
		waitFor(t, "the job to finish", func() bool { return jobsLeft(id) == 0 })
		if !deviceExists("late-gone-") {
			t.Error("removed a token registered again after the send started")
		}
	})

	t.Run("keeps a token registered again by a transaction that began before the send", func(t *testing.T) {
		register("gone-reregistered-", "ios", "production", "device", "user-24")
		reregistration, err := database.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reregistration.Rollback(ctx) }()
		var reregistrationPID uint32
		if err := reregistration.QueryRow(ctx, `UPDATE push_devices SET updated_at = now() WHERE token = $1 RETURNING pg_backend_pid()`,
			"gone-reregistered-"+app).Scan(&reregistrationPID); err != nil {
			t.Fatal(err)
		}
		id := send(alert(map[string]any{"user_ids": []string{"user-24"}}))
		waitFor(t, "the prune to wait on the registration", func() bool {
			var blocked bool
			if err := database.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid)))`,
				reregistrationPID).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			return blocked
		})
		if err := reregistration.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the job to finish", func() bool { return jobsLeft(id) == 0 })
		if !deviceExists("gone-reregistered-") {
			t.Error("removed a token registered again by a transaction that began before the send")
		}
	})

	t.Run("fails a send FCM's Retry-After delays past the retry window", func(t *testing.T) {
		register("later-", "android", "", "device", "user-20")
		id := send(alert(map[string]any{"user_ids": []string{"user-20"}}))
		waitFor(t, "the job to finish without a retry", func() bool { return jobsLeft(id) == 0 })
		if requests := len(sentTo("later-")); requests != 1 {
			t.Errorf("sent the stale alert %d times", requests)
		}
	})

	t.Run("retries a send when another send of its job is told to retry past the retry window", func(t *testing.T) {
		register("busy-beside-later-", "ios", "production", "device", "user-22")
		register("later-beside-busy-", "android", "", "device", "user-22")
		id := send(alert(map[string]any{"user_ids": []string{"user-22"}}))
		waitFor(t, "the throttled APNs send to be retried", func() bool { return len(sentTo("busy-beside-later-")) == 2 && jobsLeft(id) == 0 })
		if requests := len(sentTo("later-beside-busy-")); requests != 1 {
			t.Errorf("sent the stale alert %d times", requests)
		}
	})

	t.Run("schedules retries in separate delay buckets so a slow Retry-After does not stall faster retries", func(t *testing.T) {
		register("busy-fast-bucket-", "ios", "production", "device", "user-25")
		register("slow-retry-bucket-", "android", "", "device", "user-25")
		id := send(alert(map[string]any{"user_ids": []string{"user-25"}}))
		waitFor(t, "the fast APNs retry without waiting for FCM's 2m Retry-After", func() bool {
			return len(sentTo("busy-fast-bucket-")) == 2
		})
		if status, _ := call(http.MethodDelete, "/notifications/"+id, nil); status != http.StatusNoContent {
			t.Fatalf("cancel remaining slow retry: %d", status)
		}
		if requests := len(sentTo("slow-retry-bucket-")); requests != 1 {
			t.Errorf("slow-retry-bucket- got %d requests, want 1", requests)
		}
	})

	t.Run("keeps device tokens out of the logs when an APNs request fails in transport", func(t *testing.T) {
		logs := &lockedBuffer{}
		defaultLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
		t.Cleanup(func() { slog.SetDefault(defaultLogger) })
		register("reset-", "ios", "production", "device", "user-21")
		id := send(alert(map[string]any{"user_ids": []string{"user-21"}}))
		waitFor(t, "the reset send to be retried", func() bool { return len(sentTo("reset-")) == 2 && jobsLeft(id) == 0 })
		if requests := sentTo("reset-"); requests[1].at.Sub(requests[0].at) < 10*time.Second {
			t.Errorf("retried a reset send after %s, before 10s", requests[1].at.Sub(requests[0].at))
		}
		if !strings.Contains(logs.String(), "retrying=1") || strings.Contains(logs.String(), "reset-"+app) {
			t.Errorf("didn't log the transport failure without its device token:\n%s", logs.String())
		}
	})

	t.Run("sends once to a user listed in two jobs", func(t *testing.T) {
		register("repeated-", "ios", "production", "device", "user-17")
		id := send(alert(map[string]any{"user_ids": append(fanOut("user-17"), "user-17")}))
		waitFor(t, "the jobs to finish", func() bool { return jobsLeft(id) == 0 })
		if requests := len(sentTo("repeated-")); requests != 1 {
			t.Errorf("repeated- got %d requests", requests)
		}
	})

	t.Run("sends scheduled notifications unless cancelled", func(t *testing.T) {
		register("scheduled-", "ios", "production", "device", "user-6")
		register("cancelled-", "ios", "production", "device", "user-7")
		sendAt := time.Now().Add(2 * time.Second).Format(time.RFC3339Nano)
		send(alert(map[string]any{"user_ids": []string{"user-6"}, "send_at": sendAt}))
		cancelledID := send(alert(map[string]any{"user_ids": []string{"user-7"}, "send_at": sendAt}))
		if status, _ := call(http.MethodDelete, "/notifications/"+cancelledID, nil); status != http.StatusNoContent {
			t.Fatalf("cancel: %d", status)
		}
		if status, _ := call(http.MethodDelete, "/notifications/"+cancelledID, nil); status != http.StatusNotFound {
			t.Fatalf("second cancel: %d", status)
		}
		if len(sentTo("scheduled-")) != 0 {
			t.Fatal("scheduled notification was sent early")
		}
		waitFor(t, "scheduled delivery", func() bool { return len(sentTo("scheduled-")) == 1 })
		time.Sleep(2 * time.Second)
		if len(sentTo("cancelled-")) != 0 {
			t.Error("cancelled notification was sent")
		}
	})

	t.Run("reuses provider credentials", func(t *testing.T) {
		authorizations := map[string]bool{}
		for _, token := range []string{"ios-", "live-", "busy-ios-", "scheduled-", "sandbox-ios-"} {
			for _, request := range sentTo(token) {
				authorizations[request.authorization] = true
			}
		}
		provider.mutex.Lock()
		defer provider.mutex.Unlock()
		if len(authorizations) != 1 || provider.oauthTokenIssued != 1 {
			t.Errorf("signed %d APNs tokens and fetched %d FCM tokens, want 1 each", len(authorizations), provider.oauthTokenIssued)
		}
	})

	t.Run("listens again after losing its connection", func(t *testing.T) {
		var terminated int
		err := database.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE pg_terminate_backend(pid, 5000)) FROM pg_stat_activity
			WHERE datname = current_database() AND query = 'LISTEN "push_jobs"'`,
		).Scan(&terminated)
		if err != nil || terminated != 1 {
			t.Fatalf("terminated %d connections: %v", terminated, err)
		}
		waitFor(t, "LISTEN to reconnect", func() bool {
			var listening int
			err := database.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND query = 'LISTEN "push_jobs"'`).Scan(&listening)
			return err == nil && listening == 1
		})
	})

	t.Run("sends a burst of small notifications at once", func(t *testing.T) {
		sendAt := time.Now().Add(time.Second).Format(time.RFC3339Nano)
		var ids []string
		// NOTE: four times the pool, which jobs holding a connection across their sends couldn't reach
		for index := range 4 * databaseConnections {
			token := fmt.Sprintf("burst-%d-", index)
			register(token, "ios", "production", "device", "user-14")
			ids = append(ids, send(alert(map[string]any{"tokens": []string{token + app}, "send_at": sendAt})))
		}
		waitFor(t, "every send to be in flight", func() bool {
			for index := range ids {
				if len(sentTo(fmt.Sprintf("burst-%d-", index))) == 0 {
					return false
				}
			}
			return true
		})
		close(provider.releaseBurst)
		for _, id := range ids {
			waitFor(t, "the burst to finish", func() bool { return jobsLeft(id) == 0 })
		}
	})

	t.Run("delivers a fan-out exactly once across replicas", func(t *testing.T) {
		startService(t)
		var tokens []string
		for index := range 3 * recipientsPerJob {
			token := fmt.Sprintf("many-%d-", index)
			register(token, "android", "", "device", "user-8")
			tokens = append(tokens, token+app)
		}
		id := send(map[string]any{"push_type": "alert", "tokens": tokens, "fcm": map[string]any{"notification": map[string]any{"title": "hi"}}})
		waitFor(t, "every job to finish", func() bool { return jobsLeft(id) == 0 })
		for _, token := range tokens {
			if requests := provider.requestsFor(token); len(requests) != 1 {
				t.Fatalf("%s got %d requests", token, len(requests))
			}
		}
	})

	t.Run("wakes another replica for a fan-out while every worker of this one is busy", func(t *testing.T) {
		var stuckIDs []string
		for index := range jobWorkers {
			token := fmt.Sprintf("stuck-%d-", index)
			register(token, "ios", "production", "device", "user-11")
			// NOTE: unregistered tokens fill the job, so each stuck send holds a whole worker
			tokens := []string{token + app}
			for filler := range recipientsPerJob - 1 {
				tokens = append(tokens, fmt.Sprintf("unregistered-%d", filler))
			}
			stuckIDs = append(stuckIDs, send(alert(map[string]any{"tokens": tokens})))
		}
		waitFor(t, "every worker to be stuck", func() bool {
			for index := range jobWorkers {
				if len(sentTo(fmt.Sprintf("stuck-%d-", index))) == 0 {
					return false
				}
			}
			return true
		})
		register("woken-", "ios", "production", "device", "user-12")
		startService(t)
		// NOTE: the new replica claims this as it starts, and the sleep lets its workers go idle
		firstID := send(alert(map[string]any{"user_ids": fanOut("user-none")}))
		waitFor(t, "the new replica to take the first fan-out", func() bool { return jobsLeft(firstID) == 0 })
		time.Sleep(200 * time.Millisecond)

		sentAt := time.Now()
		send(alert(map[string]any{"user_ids": fanOut("user-12")}))
		waitFor(t, "the other replica to deliver", func() bool { return len(sentTo("woken-")) == 1 })
		if elapsed := time.Since(sentAt); elapsed > 500*time.Millisecond {
			t.Errorf("the other replica delivered after %s instead of being woken", elapsed)
		}
		close(provider.releaseStuck)
		for _, id := range stuckIDs {
			waitFor(t, "the stuck jobs to finish", func() bool { return jobsLeft(id) == 0 })
		}
	})

	t.Run("requeues the sends a stopping replica hasn't started instead of repeating the job", func(t *testing.T) {
		// NOTE: one more unsent device than a job holds
		devices := sendConcurrency + recipientsPerJob + 1
		_, err := database.Exec(ctx, `
			INSERT INTO push_devices (token, platform, kind, app, user_id, apns_environment)
			SELECT 'slow-' || i || $1, 'ios', 'device', $1, 'user-10', 'production' FROM generate_series(1, $2) AS i`,
			app, devices)
		if err != nil {
			t.Fatal(err)
		}
		slowRequests := func() (requests []int) {
			for index := range devices {
				requests = append(requests, len(sentTo(fmt.Sprintf("slow-%d", index+1))))
			}
			return requests
		}
		started := func() (count int) {
			for _, requests := range slowRequests() {
				count += requests
			}
			return count
		}
		id := send(alert(map[string]any{"user_ids": []string{"user-10"}}))
		waitFor(t, "every send slot to be taken", func() bool { return started() == sendConcurrency })

		stopService()
		close(provider.releaseSlow)
		var requeued int
		waitFor(t, "the unstarted sends to be requeued", func() bool {
			err := database.QueryRow(ctx, `SELECT coalesce(sum(jsonb_array_length(payload->'tokens')), 0) FROM push_jobs WHERE notification_id = $1`, id).Scan(&requeued)
			return err == nil && requeued > 0
		})
		if requeued != devices-sendConcurrency || started() != sendConcurrency {
			t.Fatalf("requeued %d tokens after starting %d sends", requeued, started())
		}

		startService(t)
		waitFor(t, "the requeued job to finish", func() bool { return jobsLeft(id) == 0 })
		for index, requests := range slowRequests() {
			if requests != 1 {
				t.Fatalf("slow-%d got %d requests", index+1, requests)
			}
		}
	})
}

func TestRetryAfterIsNotDoubled(t *testing.T) {
	job := &claimedJob{
		notification: notification{Attempt: 3},
		retries:      map[time.Duration][]string{},
		failures:     map[string]int{},
	}
	job.record(device{Token: "token", Platform: "android"}, result{outcome: retryable, retryAfter: 2 * time.Minute})
	if tokens := job.retries[2*time.Minute]; !slices.Equal(tokens, []string{"token"}) || len(job.retries) != 1 {
		t.Fatalf("a 2 minute Retry-After on attempt 3 got retries %v", job.retries)
	}
}

func TestRetriesGroupedByDelayBucket(t *testing.T) {
	job := &claimedJob{
		retries:  map[time.Duration][]string{},
		failures: map[string]int{},
	}
	job.record(device{Token: "apns-5xx", Platform: "ios"}, result{outcome: retryable, backoff: time.Minute})
	job.record(device{Token: "fcm-slow", Platform: "android"}, result{outcome: retryable, backoff: 10 * time.Second, retryAfter: 7 * time.Minute})
	job.record(device{Token: "fcm-near-minute", Platform: "android"}, result{outcome: retryable, retryAfter: time.Minute + 400*time.Millisecond})
	if len(job.retries) != 2 {
		t.Fatalf("got %d retry buckets (%v), want 2", len(job.retries), job.retries)
	}
	if !slices.Equal(job.retries[time.Minute], []string{"apns-5xx", "fcm-near-minute"}) {
		t.Errorf("1m bucket = %v, want [apns-5xx fcm-near-minute]", job.retries[time.Minute])
	}
	if !slices.Equal(job.retries[7*time.Minute], []string{"fcm-slow"}) {
		t.Errorf("7m bucket = %v, want [fcm-slow]", job.retries[7*time.Minute])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestAPNsNonUnwrappableTransportError(t *testing.T) {
	apnsKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	apnsKeyDER, _ := x509.MarshalPKCS8PrivateKey(apnsKey)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: apnsKeyDER})
	urls := map[string]string{"production": "https://api.push.apple.com"}
	secretToken := "secret-device-token"
	target := device{Token: secretToken, Platform: "ios", APNsEnvironment: "production"}
	job := notification{App: "com.pandoks.test", PushType: "alert", APNs: json.RawMessage(`{"aps":{"alert":"hi"}}`)}

	t.Run("nil inner url.Error does not panic or leak token", func(t *testing.T) {
		client, err := newAPNsClient(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: nil}
		}), urls, "KEY1", "TEAM1", keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		got := client.send(context.Background(), target, job)
		if got.outcome != retryable || got.backoff != transportBackoff || got.reason == "" || strings.Contains(got.reason, secretToken) {
			t.Fatalf("unexpected result %+v", got)
		}
	})

	t.Run("wrapped transport error preserves inner reason without token", func(t *testing.T) {
		client, err := newAPNsClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection reset")
		}), urls, "KEY1", "TEAM1", keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		got := client.send(context.Background(), target, job)
		if got.outcome != retryable || got.reason != "connection reset" || strings.Contains(got.reason, secretToken) {
			t.Fatalf("unexpected result %+v", got)
		}
	})
}

func TestParseRetryAfterBounds(t *testing.T) {
	hugeSeconds := strconv.FormatInt(math.MaxInt64/int64(time.Second)+1, 10)
	for _, value := range []string{hugeSeconds, "99999999999999999999999999"} {
		if got := parseRetryAfter(value); got != time.Duration(math.MaxInt64) {
			t.Errorf("parseRetryAfter(%q) = %v, want max duration", value, got)
		}
	}
	pastDate := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	for _, value := range []string{"", "0", "-60", "-99999999999999999999999999", pastDate, "not-a-date"} {
		if got := parseRetryAfter(value); got != 0 {
			t.Errorf("parseRetryAfter(%q) = %v, want 0", value, got)
		}
	}
	if got := parseRetryAfter("120"); got != 2*time.Minute {
		t.Errorf("parseRetryAfter(120) = %v, want 2m", got)
	}
	futureDate := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(futureDate); got < time.Minute || got > 3*time.Minute {
		t.Errorf("parseRetryAfter(futureDate) = %v, want ~2m", got)
	}
}

func TestRejectsAnAPNsKeyThatIsNotP256(t *testing.T) {
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	p384Key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	for name, key := range map[string]any{"RSA": rsaKey, "P-384": p384Key} {
		der, _ := x509.MarshalPKCS8PrivateKey(key)
		if _, err := newAPNsClient(nil, nil, "", "", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err == nil {
			t.Errorf("accepted a %s key as APNS_KEY", name)
		}
	}
}
