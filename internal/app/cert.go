package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/unsady/den/internal/config"
)

// certFile holds the server's certificate and its key, among den's secrets.
// No authority signs it: the app trusts it by the pin in the den:// link, so
// den needs no domain.
const certFile = "app_cert"

// certificate reads the server's certificate, making one the first time.
func certificate(cfg config.Config) (tls.Certificate, error) {
	path := filepath.Join(cfg.Secrets, certFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err = makeCertificate(path); err == nil {
			data, err = os.ReadFile(path)
		}
	}
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(data, data)
}

// certs keeps the server's certificate between connections and reads it
// again when its file changes, so one made after Unpair applies at once.
type certs struct {
	cfg config.Config

	mu   sync.Mutex
	mod  time.Time
	cert *tls.Certificate
}

func (c *certs) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	info, err := os.Stat(filepath.Join(c.cfg.Secrets, certFile))
	if err == nil && c.cert != nil && info.ModTime().Equal(c.mod) {
		return c.cert, nil
	}

	cert, err := certificate(c.cfg)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(filepath.Join(c.cfg.Secrets, certFile)); err == nil {
		c.mod = info.ModTime()
	}
	c.cert = &cert
	return c.cert, nil
}

// makeCertificate writes a new certificate to path unless one is there by
// then. The file appears whole through a link, and the first writer wins,
// so den and den app token never end up with different certificates.
func makeCertificate(path string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "den"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return err
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	data = append(data, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), certFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// pin is the SHA-256 of the certificate, in hex: what the app checks the
// server's certificate against.
func pin(cert tls.Certificate) string {
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:])
}
