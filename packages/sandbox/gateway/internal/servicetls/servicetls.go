package servicetls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
)

// Load configures either end of a connection between our services. It reads the key pair on each handshake, so a renewed certificate needs no restart.
func Load(dir string) (*tls.Config, error) {
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt")) // #nosec G304 -- fixed mount path
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot load the internal CA")
	}
	loadKeyPair := func() (*tls.Certificate, error) {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		return &pair, err
	}

	return &tls.Config{
		MinVersion:           tls.VersionTLS13,
		RootCAs:              roots,
		ClientCAs:            roots,
		GetCertificate:       func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return loadKeyPair() },
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return loadKeyPair() },
	}, nil
}
