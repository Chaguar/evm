/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package metrics

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperledger/fabric-x-evm/common"
)

func TestMetricsServer_ServesPrometheusText(t *testing.T) {
	Default().TxReceived.Inc()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv, err := NewServer(ln.Addr().String(), common.TLSConfig{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go func() {
		_ = srv.Server.Serve(ln)
	}()
	t.Cleanup(func() { _ = srv.Close() })

	body := getMetricsBody(t, "http://"+ln.Addr().String()+"/metrics", nil)
	if !strings.Contains(body, "evm_gateway_tx_received_total") {
		t.Fatalf("metrics body missing evm_gateway_tx_received_total:\n%s", body)
	}
}

func TestMetricsServer_ServesOverTLS(t *testing.T) {
	Default().TxReceived.Inc()

	dir := t.TempDir()
	certPath, keyPath := writeTestServerCert(t, dir)

	srv, err := NewServer("", common.TLSConfig{
		Mode:     "tls",
		CertPath: certPath,
		KeyPath:  keyPath,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if srv.Scheme() != "https" {
		t.Fatal("expected https for mode tls")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		_ = srv.Server.Serve(tls.NewListener(ln, srv.TLSConfig))
	}()
	t.Cleanup(func() { _ = srv.Close() })

	clientTLS := &tls.Config{InsecureSkipVerify: true} // test cert is self-signed
	body := getMetricsBody(t, "https://"+ln.Addr().String()+"/metrics", clientTLS)
	if !strings.Contains(body, "evm_gateway_tx_received_total") {
		t.Fatalf("metrics body missing evm_gateway_tx_received_total:\n%s", body)
	}
}

func TestMetricsServer_NoTLSMeansHTTP(t *testing.T) {
	for _, mode := range []string{"", "none"} {
		srv, err := NewServer("", common.TLSConfig{Mode: mode})
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if srv.Scheme() != "http" {
			t.Fatalf("mode %q should mean plain HTTP", mode)
		}
	}
}

func getMetricsBody(t *testing.T, url string, tlsConf *tls.Config) string {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	if tlsConf != nil {
		client.Transport = &http.Transport{TLSClientConfig: tlsConf}
	}

	var body string
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := client.Get(url)
		if err == nil {
			b, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				t.Fatalf("read body: %v", readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d want 200", resp.StatusCode)
			}
			body = string(b)
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s: %v", url, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func writeTestServerCert(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "metrics-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}

	certPath = filepath.Join(dir, "server.crt")
	keyPath = filepath.Join(dir, "server.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}
