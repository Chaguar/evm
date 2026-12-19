/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package app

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
	"github.com/hyperledger/fabric-x-evm/gateway/metrics"
)

func TestMetricsHTTPServer_ServesPrometheusText(t *testing.T) {
	metrics.Default().TxReceived.Inc()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := newMetricsHTTPServer(ln.Addr().String(), nil)
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() { _ = srv.Close() })

	body := getMetricsBody(t, "http://"+ln.Addr().String()+"/metrics", nil)
	if !strings.Contains(body, "evm_gateway_tx_received_total") {
		t.Fatalf("metrics body missing evm_gateway_tx_received_total:\n%s", body)
	}
}

func TestMetricsHTTPServer_ServesOverTLS(t *testing.T) {
	metrics.Default().TxReceived.Inc()

	dir := t.TempDir()
	certPath, keyPath := writeTestServerCert(t, dir)

	tlsConf, err := metricsServerTLS(common.TLSConfig{
		Mode:     "tls",
		CertPath: certPath,
		KeyPath:  keyPath,
	})
	if err != nil {
		t.Fatalf("metricsServerTLS: %v", err)
	}
	if tlsConf == nil {
		t.Fatal("expected non-nil TLS config for mode tls")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := newMetricsHTTPServer(ln.Addr().String(), tlsConf)
	go func() {
		_ = srv.Serve(tls.NewListener(ln, tlsConf))
	}()
	t.Cleanup(func() { _ = srv.Close() })

	clientTLS := &tls.Config{InsecureSkipVerify: true} // test cert is self-signed
	body := getMetricsBody(t, "https://"+ln.Addr().String()+"/metrics", clientTLS)
	if !strings.Contains(body, "evm_gateway_tx_received_total") {
		t.Fatalf("metrics body missing evm_gateway_tx_received_total:\n%s", body)
	}
}

func TestMetricsServerTLS_NoneReturnsNil(t *testing.T) {
	cfg, err := metricsServerTLS(common.TLSConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg != nil {
		t.Fatal("empty TLS config should mean plain HTTP")
	}

	cfg, err = metricsServerTLS(common.TLSConfig{Mode: "none"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg != nil {
		t.Fatal("mode none should mean plain HTTP")
	}
}

func TestMetricsHTTPServer_MTLSRequiresClientCert(t *testing.T) {
	metrics.Default().TxReceived.Inc()

	dir := t.TempDir()
	pki := writeTestMTLSCerts(t, dir)

	tlsConf, err := metricsServerTLS(common.TLSConfig{
		Mode:        "mtls",
		CertPath:    pki.serverCert,
		KeyPath:     pki.serverKey,
		CACertPaths: []string{pki.caCert},
	})
	if err != nil {
		t.Fatalf("metricsServerTLS: %v", err)
	}
	if tlsConf == nil || tlsConf.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("expected mtls server config with client auth, got %#v", tlsConf)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := newMetricsHTTPServer(ln.Addr().String(), tlsConf)
	go func() {
		_ = srv.Serve(tls.NewListener(ln, tlsConf))
	}()
	t.Cleanup(func() { _ = srv.Close() })

	url := "https://" + ln.Addr().String() + "/metrics"

	// With a client cert signed by the same CA, scrape succeeds.
	clientPair, err := tls.LoadX509KeyPair(pki.clientCert, pki.clientKey)
	if err != nil {
		t.Fatalf("load client pair: %v", err)
	}
	caPEM, err := os.ReadFile(pki.caCert)
	if err != nil {
		t.Fatalf("read ca: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("parse ca")
	}
	body := getMetricsBody(t, url, &tls.Config{
		Certificates: []tls.Certificate{clientPair},
		RootCAs:      roots,
	})
	if !strings.Contains(body, "evm_gateway_tx_received_total") {
		t.Fatalf("metrics body missing evm_gateway_tx_received_total:\n%s", body)
	}

	// Without a client cert, the handshake must fail.
	noClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots},
		},
	}
	if _, err := noClient.Get(url); err == nil {
		t.Fatal("expected mtls scrape without client cert to fail")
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
	writePEM(t, certPath, "CERTIFICATE", der)
	writeECKey(t, keyPath, key)
	return certPath, keyPath
}

type testMTLSPaths struct {
	caCert, serverCert, serverKey, clientCert, clientKey string
}

// writeTestMTLSCerts builds a tiny CA plus server and client leaf certs.
func writeTestMTLSCerts(t *testing.T, dir string) testMTLSPaths {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "metrics-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("server key: %v", err)
	}
	serverTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "metrics-test-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("server cert: %v", err)
	}

	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("client key: %v", err)
	}
	clientTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "metrics-test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTmpl, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("client cert: %v", err)
	}

	pki := testMTLSPaths{
		caCert:     filepath.Join(dir, "ca.crt"),
		serverCert: filepath.Join(dir, "server.crt"),
		serverKey:  filepath.Join(dir, "server.key"),
		clientCert: filepath.Join(dir, "client.crt"),
		clientKey:  filepath.Join(dir, "client.key"),
	}
	writePEM(t, pki.caCert, "CERTIFICATE", caDER)
	writePEM(t, pki.serverCert, "CERTIFICATE", serverDER)
	writeECKey(t, pki.serverKey, serverKey)
	writePEM(t, pki.clientCert, "CERTIFICATE", clientDER)
	writeECKey(t, pki.clientKey, clientKey)
	return pki
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeECKey(t *testing.T, path string, key *ecdsa.PrivateKey) {
	t.Helper()
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key %s: %v", path, err)
	}
}
