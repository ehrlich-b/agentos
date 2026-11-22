package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func planTestCertificate(t *testing.T) (tls.Certificate, *x509.CertPool, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "model.example"}, DNSNames: []string{"model.example"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}, roots, der
}

func planTestCredentials(t *testing.T, home string) {
	t.Helper()
	a := &planAuth{issuer: planIssuer, dir: filepath.Join(home, ".config", "agentos")}
	if err := a.save(planCredential{Issuer: planIssuer, ClientID: "oaiapp_test", AccessToken: "access", RefreshToken: "refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
}

func planTestUpgrade(conn net.Conn, br *bufio.Reader) error {
	req, err := http.ReadRequest(br)
	if err != nil {
		return err
	}
	if req.URL.Path != "/v1/responses" || req.Host != "model.example:443" || req.Header.Get("Authorization") != "Bearer access" {
		return fmt.Errorf("unexpected handshake %s %s", req.Host, req.URL.Path)
	}
	sum := sha1.Sum([]byte(req.Header.Get("Sec-Websocket-Key") + wsGUID))
	if _, err = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:])); err != nil {
		return err
	}
	f := &wsFake{conn, br}
	op, body, err := f.read()
	if err != nil {
		return err
	}
	var request map[string]any
	if op != 1 || json.Unmarshal(body, &request) != nil || request["type"] != "response.create" {
		return fmt.Errorf("invalid request: %s", body)
	}
	return f.write(1, true, completed("ok"))
}

func TestPlanWebSocketUsesModelHTTPDialAndTLS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	planTestCredentials(t, home)
	cert, roots, _ := planTestCertificate(t)
	serverResult := make(chan error, 1)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}}}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != "model.example:443" {
			return nil, fmt.Errorf("unexpected dial %s %s", network, address)
		}
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			s := tls.Server(peer, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}})
			if err := s.Handshake(); err != nil {
				serverResult <- err
				return
			}
			state := s.ConnectionState()
			if state.ServerName != "model.example" || state.NegotiatedProtocol != "http/1.1" {
				serverResult <- fmt.Errorf("TLS SNI=%q protocol=%q", state.ServerName, state.NegotiatedProtocol)
				return
			}
			serverResult <- planTestUpgrade(s, bufio.NewReader(s))
		}()
		return client, nil
	}
	httpClient := &http.Client{Transport: tr}
	client := newModelClient("https://model.example:443/v1", "")
	if err := client.configurePlan(runOptions{provider: "openai-plan", baseURL: client.base, modelHTTP: httpClient}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := wsRequest(client.plan, ctx, []json.RawMessage{planMessage("user", "hello")})
	if err != nil || response.responseID != "ok" {
		t.Fatalf("WebSocket response: %+v %v", response, err)
	}
	if err := <-serverResult; err != nil {
		t.Fatal(err)
	}
	if len(tr.TLSClientConfig.NextProtos) != 1 || tr.TLSClientConfig.NextProtos[0] != "h2" || tr.TLSClientConfig.ServerName != "" {
		t.Fatal("WebSocket mutated HTTP TLS configuration")
	}
}

func TestPlanWebSocketEnforcesTLSVerification(t *testing.T) {
	cert, roots, _ := planTestCertificate(t)
	for _, tc := range []struct {
		name   string
		config *tls.Config
	}{
		{"untrusted certificate", &tls.Config{RootCAs: x509.NewCertPool(), MaxVersion: tls.VersionTLS12}},
		{"wrong hostname", &tls.Config{RootCAs: roots, ServerName: "other.example", MaxVersion: tls.VersionTLS12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			dial := func(context.Context, string, string) (net.Conn, error) {
				client, peer := net.Pipe()
				go func() {
					defer close(done)
					defer peer.Close()
					_ = tls.Server(peer, &tls.Config{Certificates: []tls.Certificate{cert}, MaxVersion: tls.VersionTLS12}).Handshake()
				}()
				return client, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var socket planSocket
			if _, err := socket.dial(ctx, "https://model.example/v1", "access", dial, tc.config); err == nil || err.Error() != "Responses TLS handshake failed" || ctx.Err() != nil {
				socket.close()
				t.Fatalf("invalid certificate: error=%v context=%v", err, ctx.Err())
			}
			<-done
		})
	}
}
