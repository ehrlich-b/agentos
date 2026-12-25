package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func jwtForTest(t *testing.T, key *rsa.PrivateKey, issuer, audience, nonce string) string {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "test"})
	p, _ := json.Marshal(map[string]any{"iss": issuer, "aud": audience, "sub": "person", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
	s := enc(h) + "." + enc(p)
	digest := sha256.Sum256([]byte(s))
	sig, e := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if e != nil {
		t.Fatal(e)
	}
	return s + "." + enc(sig)
}

type planRoundTripFunc func(*http.Request) (*http.Response, error)

func (f planRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type authFake struct {
	issuer        string
	client        *http.Client
	key           *rsa.PrivateKey
	mu            sync.Mutex
	authorization url.Values
	refreshes     atomic.Int32
	badNonce      bool
	scope         string
	revoked       atomic.Bool
}

func newAuthFake(t *testing.T) *authFake {
	t.Helper()
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	f := &authFake{key: key, scope: planScope}
	f.issuer = "https://issuer.test"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": f.issuer, "jwks_uri": f.issuer + "/jwks", "revocation_endpoint": f.issuer + "/revoke"})
		case "/jwks":
			json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "test", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1})}}})
		case "/revoke":
			r.ParseForm()
			if r.Form.Get("token") == "refresh" && r.Form.Get("client_id") == "oaiapp_test" {
				f.revoked.Store(true)
			}
		case "/api/accounts/oauth/token":
			r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				f.refreshes.Add(1)
				json.NewEncoder(w).Encode(map[string]any{"access_token": "rotated-access", "refresh_token": "rotated-refresh", "token_type": "Bearer", "expires_in": 3600, "scope": planScope})
				return
			}
			f.mu.Lock()
			q := f.authorization
			f.mu.Unlock()
			challenge := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(challenge[:]) != q.Get("code_challenge") || r.Form.Get("redirect_uri") != q.Get("redirect_uri") || r.Form.Get("client_id") != "oaiapp_test" || r.Form.Get("resource") != planResource {
				http.Error(w, `{"error":"invalid_grant"}`, 400)
				return
			}
			nonce := q.Get("nonce")
			if f.badNonce {
				nonce = "wrong"
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "access", "refresh_token": "refresh", "token_type": "Bearer", "expires_in": 3600, "scope": f.scope, "id_token": jwtForTest(t, key, f.issuer, "oaiapp_test", nonce)})
		default:
			http.NotFound(w, r)
		}
	})
	f.client = &http.Client{Transport: planRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}
	return f
}

type planPipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPlanPipeListener() *planPipeListener {
	return &planPipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}
func (l *planPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *planPipeListener) Close() error { l.once.Do(func() { close(l.done) }); return nil }
func (l *planPipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1455}
}
func (l *planPipeListener) dial(ctx context.Context, network, address string) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case l.conns <- b:
		return a, nil
	case <-ctx.Done():
		a.Close()
		b.Close()
		return nil, ctx.Err()
	case <-l.done:
		a.Close()
		b.Close()
		return nil, net.ErrClosed
	}
}

type loginOutput struct {
	bytes.Buffer
	first chan string
}

func (w *loginOutput) Write(p []byte) (int, error) {
	if w.Len() == 0 {
		w.first <- string(p)
	}
	return w.Buffer.Write(p)
}

func loginTest(t *testing.T, f *authFake, dir string, existing *planCredential, callbackClient string) (*planAuth, string, error) {
	t.Helper()
	output := &loginOutput{first: make(chan string, 1)}
	a := &planAuth{issuer: f.issuer, dir: dir, client: f.client, output: output}
	l := newPlanPipeListener()
	a.listen = func(network, address string) (net.Listener, error) {
		if network != "tcp4" || !strings.HasPrefix(address, "127.0.0.1:") {
			t.Error("listener must use IPv4 loopback")
		}
		return l, nil
	}
	callbackClientHTTP := &http.Client{
		Transport: &http.Transport{DialContext: l.dial, DisableKeepAlives: true},
		Timeout:   5 * time.Second,
	}
	if existing != nil {
		host, e := a.hostID()
		if e != nil {
			t.Fatal(e)
		}
		existing.HostID = host
		existing.Issuer = a.issuer
		if e = a.save(*existing); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- a.login(ctx, 0, true) }()
	var printed string
	select {
	case printed = <-output.first:
	case e := <-ch:
		t.Fatalf("login exited before printing the sign-in URL: %v", e)
	case <-ctx.Done():
		t.Fatal("login did not print the sign-in URL")
	}
	u, e := url.Parse(strings.TrimSpace(strings.TrimPrefix(printed, "Open this URL to sign in: ")))
	if e != nil {
		t.Fatal(e)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" || q.Get("state") == "" {
		t.Fatal("missing PKCE, nonce or state")
	}
	f.mu.Lock()
	f.authorization = q
	f.mu.Unlock()
	callback, _ := url.Parse(q.Get("redirect_uri"))
	v := url.Values{"state": {"incorrect"}, "code": {"code"}, "client_id": {callbackClient}}
	callback.RawQuery = v.Encode()
	resp, e := callbackClientHTTP.Get(callback.String())
	if e != nil {
		t.Fatal(e)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatal("wrong state accepted")
	}
	v.Set("state", q.Get("state"))
	callback.RawQuery = v.Encode()
	resp, e = callbackClientHTTP.Get(callback.String())
	if e != nil {
		t.Fatal(e)
	}
	resp.Body.Close()
	e = <-ch
	return a, strings.TrimPrefix(output.String(), printed), e
}

func TestPlanLoginReportsSavedCredentials(t *testing.T) {
	a, output, err := loginTest(t, newAuthFake(t), t.TempDir(), nil, "oaiapp_test")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := a.load()
	if err != nil {
		t.Fatalf("credentials were not saved: %v", err)
	}
	host, err := a.hostID()
	if err != nil {
		t.Fatal(err)
	}
	if saved.HostID != host {
		t.Fatalf("saved host ID %q does not match %q", saved.HostID, host)
	}
	for _, token := range []string{saved.AccessToken, saved.RefreshToken, saved.IDToken} {
		if token == "" || strings.Contains(output, token) {
			t.Fatal("expected a saved token absent from the confirmation")
		}
	}
	want := fmt.Sprintf("Signed in: plan credentials saved to %s for host %s.\n",
		filepath.Join(a.dir, "openai-plan.json"), host)
	if output != want {
		t.Fatalf("expected exactly one confirmation line: got %q, want %q", output, want)
	}
}

func TestPlanLoginSaveFailureHasNoConfirmation(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "openai-plan.json.tmp")
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	_, output, err := loginTest(t, newAuthFake(t), dir, nil, "oaiapp_test")
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != blocked {
		t.Fatalf("expected an error writing the temporary credential file, got %v", err)
	}
	if output != "" {
		t.Fatal("a failed save printed a confirmation")
	}
}

func TestPlanLoginProtocol(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
		client   string
		badNonce bool
		scope    string
		wantErr  string
	}{{"new", false, "oaiapp_test", false, planScope, ""}, {"returning", true, "oaiapp_test", false, planScope, ""}, {"different client", true, "oaiapp_other", false, planScope, "different client"}, {"missing registration", false, "", false, planScope, "registration incomplete"}, {"nonce", false, "oaiapp_test", true, planScope, "claims"}, {"scope", false, "oaiapp_test", false, "openid", "scope"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthFake(t)
			f.badNonce = tc.badNonce
			f.scope = tc.scope
			var old *planCredential
			if tc.existing {
				old = &planCredential{ClientID: "oaiapp_test", IDToken: "hint", Sub: "person"}
			}
			a, output, e := loginTest(t, f, t.TempDir(), old, tc.client)
			if tc.wantErr != "" {
				if e == nil || !strings.Contains(e.Error(), tc.wantErr) {
					t.Fatalf("got %v", e)
				}
				if output != "" {
					t.Error("login failure printed a confirmation")
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			if tc.existing && (f.authorization.Get("client_id") != "oaiapp_test" || f.authorization.Get("id_token_hint") != "hint" || f.authorization.Get("login_hint") != "person") {
				t.Fatal("returning hints missing")
			}
			if !tc.existing && f.authorization.Get("client_id") != "dynamic_agent_client" {
				t.Fatal("wrong initial client")
			}
			info, e := os.Stat(filepath.Join(a.dir, "openai-plan.json"))
			if e != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("credential mode %v %v", info, e)
			}
			if _, e = os.Stat(filepath.Join(a.dir, "openai-plan.json.tmp")); !os.IsNotExist(e) {
				t.Fatalf("temporary file remains: %v", e)
			}
		})
	}
}
func TestPlanTokenErrorsDoNotEchoSecrets(t *testing.T) {
	a := &planAuth{issuer: "https://issuer.test", client: &http.Client{Transport: planRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		http.Error(w, `{"error":"SECRET"}`, 400)
		return w.Result(), nil
	})}, dir: t.TempDir(), output: &bytes.Buffer{}}
	_, e := a.exchange(context.Background(), url.Values{"refresh_token": {"SECRET"}})
	if e == nil || strings.Contains(e.Error(), "SECRET") {
		t.Fatalf("unsafe error %v", e)
	}
}

func TestPlanIDTokenVerification(t *testing.T) {
	f := newAuthFake(t)
	a := &planAuth{issuer: f.issuer, client: f.client, dir: t.TempDir(), output: io.Discard}
	token := jwtForTest(t, f.key, f.issuer, "oaiapp_test", "nonce")
	if sub, err := a.verifyID(context.Background(), token, "oaiapp_test", "nonce"); err != nil || sub != "person" {
		t.Fatalf("valid token rejected: %s %v", sub, err)
	}
	for _, tc := range []struct{ token, aud, nonce string }{{token, "oaiapp_other", "nonce"}, {token, "oaiapp_test", "wrong"}, {token + "x", "oaiapp_test", "nonce"}} {
		if _, err := a.verifyID(context.Background(), tc.token, tc.aud, tc.nonce); err == nil {
			t.Fatal("invalid ID token accepted")
		}
	}
}
func TestPlanModelsFilteringAndRefresh(t *testing.T) {
	f := newAuthFake(t)
	base := f.client.Transport
	var requests atomic.Int32
	f.client.Transport = planRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/models" {
			return base.RoundTrip(r)
		}
		w := httptest.NewRecorder()
		n := requests.Add(1)
		if n == 1 {
			if r.Header.Get("Authorization") != "Bearer stale" {
				t.Error("bad initial authorization")
			}
			w.WriteHeader(401)
		} else {
			if r.Header.Get("Authorization") != "Bearer rotated-access" {
				t.Error("bad refreshed authorization")
			}
			fmt.Fprint(w, `{"models":[{"slug":"first","display_name":"First","visibility":"list"},{"slug":"hidden","visibility":"private"},{"slug":"second","display_name":"Second","visibility":"list"}]}`)
		}
		return w.Result(), nil
	})
	a := &planAuth{issuer: f.issuer, dir: t.TempDir(), client: f.client, output: io.Discard}
	if e := a.save(planCredential{Issuer: a.issuer, ClientID: "oaiapp_test", AccessToken: "stale", RefreshToken: "refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if e := a.models(context.Background(), "https://api.test/v1", &out); e != nil {
		t.Fatal(e)
	}
	if out.String() != "first\tFirst\nsecond\tSecond\n" || f.refreshes.Load() != 1 {
		t.Fatalf("unexpected models %q refreshes %d", out.String(), f.refreshes.Load())
	}
}
