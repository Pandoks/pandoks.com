package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sandbox/gateway/internal/servicetls"
	"testing"
	"time"
)

type testCA struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{certificate, key}
}

// issue writes the files of a mounted cert-manager Secret and returns the new certificate's serial number.
func (ca testCA) issue(t *testing.T, dir, name string, usages ...x509.ExtKeyUsage) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{NotAfter: time.Now().Add(time.Hour), DNSNames: []string{name}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: usages}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.certificate, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for file, block := range map[string]*pem.Block{
		"ca.crt":  {Type: "CERTIFICATE", Bytes: ca.certificate.Raw},
		"tls.crt": {Type: "CERTIFICATE", Bytes: der},
		"tls.key": {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(dir, file), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	issued, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return issued.SerialNumber.String()
}

func loadTLS(t *testing.T, dir string) *tls.Config {
	t.Helper()
	config, err := servicetls.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// serveDevices listens the way main does on :8083 and returns the URL.
func serveDevices(t *testing.T, dir string, handler http.Handler) string {
	t.Helper()
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", requireWorkspaceAccess(loadTLS(t, dir)))
	if err != nil {
		t.Fatal(err)
	}
	server := newHTTPServer(handler)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String()
}

type devicesReply struct {
	status       int
	serverSerial string
	body         string
}

func getDevices(url string, config *tls.Config) (devicesReply, error) {
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: true}, Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url+"/api/devices", nil)
	if err != nil {
		return devicesReply{}, err
	}
	req.Header.Set(identityHeader, aliceLogin)
	resp, err := client.Do(req)
	if err != nil {
		return devicesReply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return devicesReply{resp.StatusCode, resp.TLS.PeerCertificates[0].SerialNumber.String(), string(body)}, err
}

func TestDevicePortAdmitsOnlyWorkspaceAccess(t *testing.T) {
	h := newRunTestHarness(t)
	ca, otherCA := newTestCA(t), newTestCA(t)
	serverDir := t.TempDir()
	ca.issue(t, serverDir, "sandbox-gateway", x509.ExtKeyUsageServerAuth)
	url := serveDevices(t, serverDir, h.gw.deviceHandler())

	for _, tc := range []struct {
		name   string
		issuer testCA
		client string
		usage  x509.ExtKeyUsage
		admit  bool
	}{
		{"workspace-access", ca, workspaceAccessName, x509.ExtKeyUsageClientAuth, true},
		{"another service", ca, "patroni.main.svc.cluster.local", x509.ExtKeyUsageClientAuth, false},
		{"another CA", otherCA, workspaceAccessName, x509.ExtKeyUsageClientAuth, false},
		{"a server certificate", ca, workspaceAccessName, x509.ExtKeyUsageServerAuth, false},
	} {
		dir := t.TempDir()
		tc.issuer.issue(t, dir, tc.client, tc.usage)
		config := loadTLS(t, dir)
		config.RootCAs = loadTLS(t, serverDir).RootCAs
		reply, err := getDevices(url, config)
		if tc.admit != (err == nil) || (tc.admit && reply.status != http.StatusOK) {
			t.Errorf("%s: reply = %+v, %v", tc.name, reply, err)
		}
	}

	if reply, err := getDevices(url, &tls.Config{RootCAs: loadTLS(t, serverDir).RootCAs}); err == nil {
		t.Errorf("no certificate: reply = %+v", reply)
	}
}

func TestRenewedCertificatesNeedNoRestart(t *testing.T) {
	ca := newTestCA(t)
	serverDir, clientDir := t.TempDir(), t.TempDir()
	issue := func() (server, client string) {
		return ca.issue(t, serverDir, "sandbox-gateway", x509.ExtKeyUsageServerAuth), ca.issue(t, clientDir, workspaceAccessName, x509.ExtKeyUsageClientAuth)
	}
	server, client := issue()
	url := serveDevices(t, serverDir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, r.TLS.PeerCertificates[0].SerialNumber)
	}))
	config := loadTLS(t, clientDir)

	for _, step := range []string{"first", "renewed"} {
		reply, err := getDevices(url, config)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if reply.serverSerial != server || reply.body != client {
			t.Errorf("%s: serials = %s, %s; want %s, %s", step, reply.serverSerial, reply.body, server, client)
		}
		server, client = issue()
	}
}
