package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Apple rejects provider tokens older than 60 minutes and refreshes more often than every 20.
const providerTokenLifetime = 50 * time.Minute

type apnsClient struct {
	httpClient *http.Client
	urls       map[string]string
	keyID      string
	teamID     string
	key        *ecdsa.PrivateKey

	mutex         sync.Mutex
	token         string
	tokenIssuedAt time.Time
}

func newAPNsClient(transport http.RoundTripper, urls map[string]string, keyID, teamID string, keyPEM []byte) (*apnsClient, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("APNS_KEY is not a PEM encoded .p8 key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse APNS_KEY: %w", err)
	}
	// NOTE: the signature's fixed 32-byte halves fit only P-256, the curve of every APNs .p8 key
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("APNS_KEY isn't a P-256 ECDSA key, the kind of an APNs .p8 key")
	}
	return &apnsClient{
		httpClient: &http.Client{Transport: transport, Timeout: 30 * time.Second},
		urls:       urls,
		keyID:      keyID,
		teamID:     teamID,
		key:        key,
	}, nil
}

func (client *apnsClient) providerToken() (string, error) {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	if time.Since(client.tokenIssuedAt) < providerTokenLifetime {
		return client.token, nil
	}

	issuedAt := time.Now()
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": client.keyID})
	claims, _ := json.Marshal(map[string]any{"iss": client.teamID, "iat": issuedAt.Unix()})
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	signatureR, signatureS, err := ecdsa.Sign(rand.Reader, client.key, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign APNs provider token: %w", err)
	}
	signature := make([]byte, 64)
	signatureR.FillBytes(signature[:32])
	signatureS.FillBytes(signature[32:])

	client.token = signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
	client.tokenIssuedAt = issuedAt
	return client.token, nil
}

func (client *apnsClient) send(ctx context.Context, device device, job notification) result {
	topic, priority := job.App, "10"
	switch job.PushType {
	case "liveactivity":
		topic = job.App + ".push-type.liveactivity"
	case "background":
		priority = "5"
	}
	providerToken, err := client.providerToken()
	if err != nil {
		return result{outcome: failed, reason: err.Error()}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.urls[device.APNsEnvironment]+"/3/device/"+url.PathEscape(device.Token), bytes.NewReader(job.APNs))
	if err != nil {
		return result{outcome: failed, reason: err.Error()}
	}
	request.Header.Set("authorization", "bearer "+providerToken)
	request.Header.Set("apns-topic", topic)
	request.Header.Set("apns-push-type", job.PushType)
	request.Header.Set("apns-priority", priority)

	response, err := client.httpClient.Do(request)
	if err != nil {
		// NOTE: unwrap every url.Error so the request URL (containing the device token) never reaches logs
		var urlErr *url.Error
		unwrapped := false
		for errors.As(err, &urlErr) {
			err = urlErr.Err
			unwrapped = true
		}
		reason := "apns transport error"
		if unwrapped && err != nil {
			reason = err.Error()
		}
		return result{outcome: retryable, reason: reason, backoff: transportBackoff}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusOK {
		return result{outcome: delivered}
	}

	var rejection struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(response.Body).Decode(&rejection)
	reason := fmt.Sprintf("apns %d %s", response.StatusCode, rejection.Reason)
	switch {
	// NOTE: the token went to the host of its registered environment, so BadDeviceToken means it's invalid
	case response.StatusCode == http.StatusGone || rejection.Reason == "BadDeviceToken":
		return result{outcome: unregistered, reason: reason}
	case response.StatusCode == http.StatusTooManyRequests:
		return result{outcome: retryable, reason: reason}
	case response.StatusCode >= http.StatusInternalServerError:
		// NOTE: a minute, not the 15 Apple asks for, so the retries end before the alert goes stale
		return result{outcome: retryable, reason: reason, backoff: time.Minute}
	default:
		return result{outcome: failed, reason: reason}
	}
}
