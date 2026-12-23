package app

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unsady/den/internal/config"
	"github.com/unsady/den/internal/events"
)

// The app reaches den over TLS, and the certificate it sees is the one the
// pin in the link names.
func TestServeTLS(t *testing.T) {
	cfg := config.Config{Secrets: t.TempDir(), State: t.TempDir()}
	token, pinned, err := Pair(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(cfg.Secrets, certFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("certificate file: %v %v", info, err)
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()

	s := New(cfg, nil, nil, nil, nil, &events.Hub{Dir: t.TempDir()})
	served := make(chan error, 1)
	go func() { served <- s.Serve(t.Context(), addr) }()

	var seen string
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			seen = pin(tls.Certificate{Certificate: [][]byte{state.PeerCertificates[0].Raw}})
			return nil
		},
	}}}

	var response *http.Response
	for range 50 {
		select {
		case err := <-served:
			t.Fatalf("serve: %v", err)
		default:
		}
		req, _ := http.NewRequest("GET", "https://"+addr+"/nothing", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if response, err = client.Do(req); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if seen != pinned {
		t.Fatalf("pin = %s, the server shows %s", pinned, seen)
	}
}

// den and den app token may make the certificate at once; both end up with
// the one on disk.
func TestCertificateOnce(t *testing.T) {
	cfg := config.Config{Secrets: t.TempDir()}
	pins := make(chan string, 8)
	for range cap(pins) {
		go func() {
			cert, err := certificate(cfg)
			if err != nil {
				t.Error(err)
			}
			pins <- pin(cert)
		}()
	}

	first := <-pins
	for range cap(pins) - 1 {
		if p := <-pins; p != first {
			t.Fatalf("pins differ: %s, %s", first, p)
		}
	}
	if entries, _ := os.ReadDir(cfg.Secrets); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}
