package main

// ChatGPT plan credentials stay in the client process and are never passed to a world.
import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const planResource = "https://api.openai.com/v1"
const planScope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
const planIssuer = "https://auth.openai.com"

type planCredential struct {
	Sub          string    `json:"sub"`
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"client_id"`
	HostID       string    `json:"host_id"`
	IDToken      string    `json:"id_token"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	Expiry       time.Time `json:"expiry"`
	Scopes       string    `json:"scopes"`
	SavedAt      time.Time `json:"saved_at"`
}
type planDiscovery struct {
	Issuer     string `json:"issuer"`
	JWKS       string `json:"jwks_uri"`
	Revocation string `json:"revocation_endpoint"`
}
type planTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}
type planAuth struct {
	listen      func(string, string) (net.Listener, error)
	issuer, dir string
	client      *http.Client
	output      io.Writer
	secretMu    sync.RWMutex
	secrets     map[string]bool
}

func newPlanAuth() (*planAuth, error) {
	home, e := os.UserHomeDir()
	if e != nil {
		return nil, e
	}
	return &planAuth{issuer: planIssuer, dir: filepath.Join(home, ".config", "agentos"), client: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}, output: os.Stdout}, nil
}
func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func (a *planAuth) hostID() (id string, err error) {
	err = a.locked(func() error { var e error; id, e = a.hostIDLocked(); return e })
	return
}
func (a *planAuth) hostIDLocked() (string, error) {
	if e := os.MkdirAll(a.dir, 0700); e != nil {
		return "", e
	}
	p := filepath.Join(a.dir, "openai-host-id")
	if b, e := os.ReadFile(p); e == nil {
		s := strings.TrimSpace(string(b))
		if !strings.HasPrefix(s, "urn:uuid:") {
			return "", errors.New("invalid saved host ID")
		}
		return s, nil
	} else if !os.IsNotExist(e) {
		return "", e
	}
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	id := fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	f, e := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(e) {
		return "", errors.New("host ID appeared while locked")
	}
	if e != nil {
		return "", e
	}
	_, e = f.WriteString(id + "\n")
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	return id, e
}
func (a *planAuth) load() (planCredential, error) {
	var c planCredential
	b, e := os.ReadFile(filepath.Join(a.dir, "openai-plan.json"))
	if e != nil {
		return c, e
	}
	e = json.Unmarshal(b, &c)
	if e == nil {
		a.remember(c)
	}
	return c, e
}
func (a *planAuth) remember(c planCredential) {
	a.secretMu.Lock()
	defer a.secretMu.Unlock()
	if a.secrets == nil {
		a.secrets = map[string]bool{}
	}
	for _, s := range []string{c.AccessToken, c.RefreshToken, c.IDToken} {
		if s != "" {
			a.secrets[s] = true
		}
	}
}
func (a *planAuth) redact(v any) any {
	a.secretMu.RLock()
	defer a.secretMu.RUnlock()
	for s := range a.secrets {
		v = redactValue(v, s)
	}
	return v
}

// redactHandshakeBody redacts before truncating, including credentials cut at the boundary.
func (a *planAuth) redactHandshakeBody(body string) string {
	a.secretMu.RLock()
	defer a.secretMu.RUnlock()
	for secret := range a.secrets {
		body = strings.ReplaceAll(body, secret, "[redacted]")
	}
	if len(body) > 300 {
		body = body[:300]
	}
	for secret := range a.secrets {
		max := len(secret) - 1
		if max > len(body) {
			max = len(body)
		}
		for n := max; n > 0; n-- {
			if strings.HasSuffix(body, secret[:n]) {
				body = body[:len(body)-n] + "[redacted]"
				break
			}
		}
	}
	return body
}
func (a *planAuth) save(c planCredential) error {
	a.remember(c)
	if e := os.MkdirAll(a.dir, 0700); e != nil {
		return e
	}
	b, e := json.Marshal(c)
	if e != nil {
		return e
	}
	tmp := filepath.Join(a.dir, "openai-plan.json.tmp")
	f, e := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(tmp, filepath.Join(a.dir, "openai-plan.json"))
}
func (a *planAuth) locked(fn func() error) error {
	return a.lockedContext(context.Background(), fn)
}
func (a *planAuth) lockedContext(ctx context.Context, fn func() error) error {
	if e := os.MkdirAll(a.dir, 0700); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(a.dir, "openai-plan.json.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if ctx.Value(timedAttemptKey{}) == nil {
		if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); e != nil {
			return e
		}
	} else {
		for {
			if e = ctx.Err(); e != nil {
				return e
			}
			e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if e == nil {
				break
			}
			if e != syscall.EWOULDBLOCK && e != syscall.EAGAIN {
				return e
			}
			timer := time.NewTimer(20 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}
func (a *planAuth) discovery(ctx context.Context) (planDiscovery, error) {
	var d planDiscovery
	req, e := http.NewRequestWithContext(ctx, "GET", a.issuer+"/.well-known/openid-configuration", nil)
	if e != nil {
		return d, e
	}
	resp, e := doRequest(a.client, req)
	if e != nil {
		return d, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return d, fmt.Errorf("discovery HTTP %d", resp.StatusCode)
	}
	e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d)
	if e == nil && d.Issuer != a.issuer {
		return d, errors.New("unexpected OpenID issuer")
	}
	return d, e
}
func (a *planAuth) exchange(ctx context.Context, form url.Values) (planTokens, error) {
	var t planTokens
	req, e := http.NewRequestWithContext(ctx, "POST", a.issuer+"/api/accounts/oauth/token", strings.NewReader(form.Encode()))
	if e != nil {
		return t, e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, e := doRequest(a.client, req)
	if e != nil {
		return t, errors.New("token endpoint unavailable")
	}
	defer resp.Body.Close()
	if e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); e != nil {
		return t, errors.New("invalid token response")
	}
	if resp.StatusCode != 200 {
		if t.Error == "invalid_grant" {
			return t, errInvalidGrant
		}
		return t, fmt.Errorf("token endpoint HTTP %d", resp.StatusCode)
	}
	if t.AccessToken == "" || t.TokenType == "" || t.ExpiresIn <= 0 {
		return t, errors.New("incomplete token response")
	}
	return t, nil
}

var errInvalidGrant = errors.New("invalid grant; start sign-in again")

func hasPlanScope(scopes string) bool {
	for _, s := range strings.Fields(scopes) {
		if s == "chatgpt.tokens.use.direct" {
			return true
		}
	}
	return false
}
func (a *planAuth) verifyID(ctx context.Context, token, clientID, nonce string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("invalid ID token")
	}
	decode := base64.RawURLEncoding.DecodeString
	hb, e := decode(parts[0])
	if e != nil {
		return "", errors.New("invalid ID token header")
	}
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &h) != nil || h.Alg != "RS256" || h.Kid == "" {
		return "", errors.New("invalid ID token algorithm")
	}
	d, e := a.discovery(ctx)
	if e != nil {
		return "", e
	}
	req, e := http.NewRequestWithContext(ctx, "GET", d.JWKS, nil)
	if e != nil {
		return "", e
	}
	resp, e := doRequest(a.client, req)
	if e != nil {
		return "", errors.New("JWKS unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", errors.New("JWKS unavailable")
	}
	var keys struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
			Use string `json:"use"`
			Alg string `json:"alg"`
		} `json:"keys"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&keys) != nil {
		return "", errors.New("invalid JWKS")
	}
	sig, e := decode(parts[2])
	if e != nil {
		return "", errors.New("invalid ID token signature")
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, k := range keys.Keys {
		if k.Kid != h.Kid || k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		n, ne := decode(k.N)
		eb, ee := decode(k.E)
		if ne != nil || ee != nil || len(eb) == 0 || len(eb) > 4 {
			continue
		}
		ex := 0
		for _, b := range eb {
			ex = ex*256 + int(b)
		}
		if ex < 3 {
			continue
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: ex}
		if pub.N.BitLen() < 2048 {
			continue
		}
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sig) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return "", errors.New("ID token signature verification failed")
	}
	payload, e := decode(parts[1])
	if e != nil {
		return "", errors.New("invalid ID token claims")
	}
	var claims struct {
		Issuer   string          `json:"iss"`
		Sub      string          `json:"sub"`
		Audience json.RawMessage `json:"aud"`
		Expiry   int64           `json:"exp"`
		Nonce    string          `json:"nonce"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", errors.New("invalid ID token claims")
	}
	var aud string
	var auds []string
	ok := json.Unmarshal(claims.Audience, &aud) == nil && aud == clientID
	if json.Unmarshal(claims.Audience, &auds) == nil {
		for _, v := range auds {
			if v == clientID {
				ok = true
			}
		}
	}
	if claims.Issuer != a.issuer || claims.Sub == "" || !ok || claims.Expiry <= time.Now().Unix() || claims.Nonce != nonce {
		return "", errors.New("ID token claims verification failed")
	}
	return claims.Sub, nil
}
func (a *planAuth) login(ctx context.Context, port int, noBrowser bool) error {
	if port < 0 || port > 65535 {
		return errors.New("invalid login port")
	}
	host, e := a.hostID()
	if e != nil {
		return e
	}
	old, e := a.load()
	if e != nil && !os.IsNotExist(e) {
		return errors.New("cannot read saved plan credentials")
	}
	if old.ClientID != "" && (old.Issuer != a.issuer || old.HostID != host) {
		return errors.New("saved plan identity does not match this host")
	}
	listen := a.listen
	if listen == nil {
		listen = net.Listen
	}
	listener, e := listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if e != nil {
		return e
	}
	defer listener.Close()
	redirect := "http://" + listener.Addr().String() + "/auth/callback"
	state, e := randomString(32)
	if e != nil {
		return e
	}
	nonce, e := randomString(32)
	if e != nil {
		return e
	}
	verifier, e := randomString(32)
	if e != nil {
		return e
	}
	challenge := sha256.Sum256([]byte(verifier))
	clientID := old.ClientID
	if clientID == "" {
		clientID = "dynamic_agent_client"
	}
	q := url.Values{"client_id": {clientID}, "agent_name_hint": {"AgentOS"}, "ext_agent_host_id": {host}, "response_type": {"code"}, "redirect_uri": {redirect}, "state": {state}, "nonce": {nonce}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}, "scope": {planScope}, "resource": {planResource}}
	if old.ClientID != "" {
		q.Set("id_token_hint", old.IDToken)
		q.Set("login_hint", old.Sub)
	}
	authURL := a.issuer + "/api/accounts/authorize?" + q.Encode()
	ch := make(chan url.Values, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}
		v := r.URL.Query()
		if v.Get("state") != state {
			http.Error(w, "invalid state", 400)
			return
		}
		select {
		case ch <- v:
			fmt.Fprint(w, "Sign-in response received. You can close this window.")
		default:
			http.Error(w, "callback already received", 409)
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	defer func() {
		// Let the callback handler finish its HTTP response before stopping the listener.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		_ = srv.Close()
	}()
	go srv.Serve(listener)
	fmt.Fprintln(a.output, "Open this URL to sign in:", authURL)
	if !noBrowser {
		if e := exec.Command("open", authURL).Start(); e != nil {
			fmt.Fprintln(a.output, "Could not open a browser; use the URL above.")
		}
	}
	var v url.Values
	select {
	case <-ctx.Done():
		return ctx.Err()
	case v = <-ch:
	}
	if v.Get("error") == "access_denied" {
		return errors.New("sign-in denied")
	}
	if v.Get("error") != "" {
		return errors.New("authorization failed")
	}
	issued := v.Get("client_id")
	if old.ClientID == "" {
		if !strings.HasPrefix(issued, "oaiapp_") {
			return errors.New("registration incomplete: missing issued client ID")
		}
		clientID = issued
	} else if issued != "" && issued != old.ClientID {
		return errors.New("authorization returned a different client ID")
	}
	if v.Get("code") == "" {
		return errors.New("authorization returned no code")
	}
	tok, e := a.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {v.Get("code")}, "code_verifier": {verifier}, "redirect_uri": {redirect}, "resource": {planResource}})
	if e != nil {
		return e
	}
	if tok.IDToken == "" || tok.RefreshToken == "" {
		return errors.New("incomplete authorization token response")
	}
	sub, e := a.verifyID(ctx, tok.IDToken, clientID, nonce)
	if e != nil {
		return e
	}
	if !hasPlanScope(tok.Scope) {
		return errors.New("required chatgpt.tokens.use.direct scope not granted")
	}
	now := time.Now().UTC()
	cred := planCredential{Sub: sub, Issuer: a.issuer, ClientID: clientID, HostID: host, IDToken: tok.IDToken, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.TokenType, Expiry: now.Add(time.Duration(tok.ExpiresIn) * time.Second), Scopes: tok.Scope, SavedAt: now}
	if err := a.locked(func() error { return a.save(cred) }); err != nil {
		return err
	}
	oneLine := strings.NewReplacer("\r", "\\r", "\n", "\\n")
	fmt.Fprintf(a.output, "Signed in: plan credentials saved to %s for host %s.\n",
		oneLine.Replace(filepath.Join(a.dir, "openai-plan.json")), oneLine.Replace(cred.HostID))
	return nil
}
func (a *planAuth) accessToken(ctx context.Context, force bool, stale string) (string, error) {
	var token string
	e := a.lockedContext(ctx, func() error {
		c, e := a.load()
		if e != nil {
			return errors.New("cannot read plan credentials; run agentos login openai")
		}
		if c.Issuer != a.issuer || !strings.HasPrefix(c.ClientID, "oaiapp_") || c.RefreshToken == "" || !hasPlanScope(c.Scopes) {
			return errors.New("invalid plan credentials or missing required scope")
		}
		if (!force || stale != "" && c.AccessToken != stale) && time.Until(c.Expiry) > time.Minute {
			token = c.AccessToken
			return nil
		}
		t, e := a.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ClientID}, "refresh_token": {c.RefreshToken}, "resource": {planResource}})
		if e != nil {
			return e
		}
		if t.Scope != "" {
			c.Scopes = t.Scope
		}
		if !hasPlanScope(c.Scopes) {
			return errors.New("required chatgpt.tokens.use.direct scope not granted")
		}
		if t.RefreshToken != "" {
			c.RefreshToken = t.RefreshToken
		}
		c.AccessToken = t.AccessToken
		c.TokenType = t.TokenType
		c.SavedAt = time.Now().UTC()
		c.Expiry = c.SavedAt.Add(time.Duration(t.ExpiresIn) * time.Second)
		if e = a.save(c); e != nil {
			return errors.New("failed to save refreshed credentials")
		}
		token = c.AccessToken
		return nil
	})
	return token, e
}
func (a *planAuth) logout(ctx context.Context) error {
	return a.locked(func() error {
		c, e := a.load()
		if os.IsNotExist(e) {
			return nil
		}
		if e != nil {
			return errors.New("cannot read plan credentials")
		}
		confirmed := false
		d, e := a.discovery(ctx)
		if e == nil && d.Revocation != "" {
			for i := 0; i < 3; i++ {
				form := url.Values{"token": {c.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {c.ClientID}}
				req, err := http.NewRequestWithContext(ctx, "POST", d.Revocation, strings.NewReader(form.Encode()))
				if err != nil {
					break
				}
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				resp, err := doRequest(a.client, req)
				if err == nil {
					io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					resp.Body.Close()
					if resp.StatusCode == 200 {
						confirmed = true
						break
					}
					if resp.StatusCode < 500 {
						break
					}
				}
				if i < 2 {
					select {
					case <-ctx.Done():
						i = 3
					case <-time.After(time.Duration(1<<i) * time.Second):
					}
				}
			}
		}
		if e := os.Remove(filepath.Join(a.dir, "openai-plan.json")); e != nil && !os.IsNotExist(e) {
			return errors.New("could not remove plan credentials")
		}
		if !confirmed {
			return errors.New("revocation was not confirmed; disconnect AgentOS in ChatGPT Settings")
		}
		return nil
	})
}
func parsePlanLogin(args []string) error {
	if len(args) == 0 || args[0] != "openai" {
		return errors.New("usage: agentos login openai [--port 1455] [--no-browser]")
	}
	f := flag.NewFlagSet("login openai", flag.ContinueOnError)
	port := f.Int("port", 1455, "loopback callback port")
	noBrowser := f.Bool("no-browser", false, "print authorization URL without opening browser")
	if e := f.Parse(args[1:]); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return errors.New("unexpected login arguments")
	}
	a, e := newPlanAuth()
	if e != nil {
		return e
	}
	for {
		err := a.login(context.Background(), *port, *noBrowser)
		if !errors.Is(err, errInvalidGrant) {
			return err
		}
		fmt.Fprintln(a.output, "The authorization code expired; starting sign-in again.")
	}
}
func parsePlanLogout(args []string) error {
	if len(args) != 1 || args[0] != "openai" {
		return errors.New("usage: agentos logout openai")
	}
	a, e := newPlanAuth()
	if e != nil {
		return e
	}
	return a.logout(context.Background())
}

func (a *planAuth) models(ctx context.Context, endpoint string, out io.Writer) error {
	token, err := a.accessToken(ctx, false, "")
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(endpoint, "/")+"/models", nil)
		if err != nil {
			return errors.New("invalid models endpoint")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := doRequest(a.client, req)
		if err != nil {
			return errors.New("models endpoint unavailable")
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			token, err = a.accessToken(ctx, true, token)
			if err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return fmt.Errorf("models endpoint HTTP %d", resp.StatusCode)
		}
		var result struct {
			Data []struct {
				Slug        string `json:"slug"`
				DisplayName string `json:"display_name"`
				Visibility  string `json:"visibility"`
			} `json:"models"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return errors.New("invalid models response")
		}
		for _, m := range result.Data {
			if m.Visibility == "list" {
				if _, err = fmt.Fprintf(out, "%s\t%s\n", m.Slug, m.DisplayName); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return errors.New("models authorization failed")
}
func parsePlanModels(args []string) error {
	f := flag.NewFlagSet("models", flag.ContinueOnError)
	provider := f.String("provider", "", "provider (openai-plan)")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || *provider != "openai-plan" {
		return errors.New("usage: agentos models --provider openai-plan")
	}
	a, err := newPlanAuth()
	if err != nil {
		return err
	}
	return a.models(context.Background(), planResource, os.Stdout)
}
