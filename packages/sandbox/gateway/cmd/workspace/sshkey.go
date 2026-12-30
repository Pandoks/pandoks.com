package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

const minRSABits = 2048

type publicKey struct {
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint"`
	line        string
}

func parsePublicKey(text string) (publicKey, error) {
	text = strings.TrimSpace(text)
	if strings.Contains(text, "PRIVATE KEY") {
		return publicKey{}, errors.New("this is a private key; send the .pub file instead")
	}
	fields := strings.Fields(text)
	if len(fields) < 2 || strings.ContainsAny(text, "\r\n") {
		return publicKey{}, errors.New(`must be one line such as "ssh-ed25519 AAAA..."`)
	}
	keyType := fields[0]
	blob, err := base64.StdEncoding.Strict().DecodeString(fields[1])
	if err != nil {
		return publicKey{}, errors.New("key data is not valid base64")
	}

	var parts [][]byte
	for rest := blob; len(rest) > 0; {
		if len(rest) < 4 || int64(binary.BigEndian.Uint32(rest)) > int64(len(rest)-4) {
			return publicKey{}, errors.New("key data is truncated")
		}
		end := 4 + int(binary.BigEndian.Uint32(rest))
		parts = append(parts, rest[4:end])
		rest = rest[end:]
	}
	if len(parts) == 0 || string(parts[0]) != keyType {
		return publicKey{}, errors.New("key data does not match its type")
	}

	valid := false
	switch keyType {
	case "ssh-ed25519":
		valid = len(parts) == 2 && len(parts[1]) == ed25519.PublicKeySize
	case "sk-ssh-ed25519@openssh.com":
		valid = len(parts) == 3 && len(parts[1]) == ed25519.PublicKeySize
	case "ecdsa-sha2-nistp256":
		valid = len(parts) == 3 && isCurvePoint("nistp256", elliptic.P256(), parts)
	case "ecdsa-sha2-nistp384":
		valid = len(parts) == 3 && isCurvePoint("nistp384", elliptic.P384(), parts)
	case "ecdsa-sha2-nistp521":
		valid = len(parts) == 3 && isCurvePoint("nistp521", elliptic.P521(), parts)
	case "sk-ecdsa-sha2-nistp256@openssh.com":
		valid = len(parts) == 4 && isCurvePoint("nistp256", elliptic.P256(), parts)
	case "ssh-rsa":
		if len(parts) == 3 && new(big.Int).SetBytes(parts[2]).BitLen() < minRSABits {
			return publicKey{}, fmt.Errorf("RSA keys need at least %d bits", minRSABits)
		}
		valid = len(parts) == 3
	default:
		return publicKey{}, fmt.Errorf("key type %q is not supported; use ssh-ed25519", keyType)
	}
	if !valid {
		return publicKey{}, fmt.Errorf("key data is not a valid %s key", keyType)
	}

	digest := sha256.Sum256(blob)
	return publicKey{
		Type:        keyType,
		Fingerprint: "SHA256:" + base64.RawStdEncoding.EncodeToString(digest[:]),
		line:        keyType + " " + base64.StdEncoding.EncodeToString(blob),
	}, nil
}

func isCurvePoint(name string, curve elliptic.Curve, parts [][]byte) bool {
	_, err := ecdsa.ParseUncompressedPublicKey(curve, parts[2])
	return string(parts[1]) == name && err == nil
}

// NOTE: ECDSA because OpenSSH 9.2 in the Debian 12 images cannot read a PEM Ed25519 key.
func generateHostKey() (privatePEM, publicLine string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		return "", "", err
	}

	const keyType = "ecdsa-sha2-nistp256"
	var blob []byte
	for _, part := range [][]byte{[]byte(keyType), []byte("nistp256"), point} {
		blob = binary.BigEndian.AppendUint32(blob, uint32(len(part))) // #nosec G115 -- parts are at most 65 bytes
		blob = append(blob, part...)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		keyType + " " + base64.StdEncoding.EncodeToString(blob), nil
}
