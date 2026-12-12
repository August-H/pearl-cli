package chatgpt

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHardeningCredentialFileMustBePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	c := NewClient()
	testCredentials(t, c, time.Now().Add(time.Hour))
	path := filepath.Join(os.Getenv("PEARL_CONFIG_DIR"), "chatgpt.json")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.withCredentials(context.Background(), func(string, *credentials) error { return nil }); err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("world-readable credentials accepted: %v", err)
	}
}

func TestHardeningCredentialFileRejectsSymlinkAndOversize(t *testing.T) {
	c := NewClient()
	testCredentials(t, c, time.Now().Add(time.Hour))
	dir := os.Getenv("PEARL_CONFIG_DIR")
	path := filepath.Join(dir, "chatgpt.json")

	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err == nil {
		if err := c.withCredentials(context.Background(), func(string, *credentials) error { return nil }); err == nil {
			t.Error("symlinked credentials accepted")
		}
		os.Remove(path)
	}

	big := `{"ext_agent_host_id":"` + strings.Repeat("a", maxCredentialsBytes) + `"}`
	if err := os.WriteFile(path, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.withCredentials(context.Background(), func(string, *credentials) error { return nil }); err == nil {
		t.Error("oversized credentials accepted")
	}
}

func TestHardeningLockFileRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("O_NOFOLLOW")
	}
	dir := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", dir)
	target := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "chatgpt.lock")); err != nil {
		t.Skip(err)
	}
	if err := NewClient().withCredentials(context.Background(), func(string, *credentials) error { return nil }); err == nil {
		t.Fatal("symlinked lock file accepted")
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("lock symlink target modified: %v %v", info, err)
	}
}

func TestHardeningIDTokenIsNotPersisted(t *testing.T) {
	c := NewClient()
	testCredentials(t, c, time.Now().Add(time.Hour))
	if err := c.withCredentials(context.Background(), func(dir string, s *credentials) error {
		s.Accounts[0].IDToken = "header.payload.signature-secret"
		return saveCredentials(dir, s)
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv("PEARL_CONFIG_DIR"), "chatgpt.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "signature-secret") || strings.Contains(string(data), "id_token") {
		t.Fatal("ID token persisted to disk")
	}
	entries, _ := os.ReadDir(os.Getenv("PEARL_CONFIG_DIR"))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".chatgpt-") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestHardeningValidators(t *testing.T) {
	for id, want := range map[string]bool{
		"oaiapp_abc-123":         true,
		"":                       false,
		"has space":              false,
		"tab\tid":                false,
		"nl\nid":                 false,
		"del\x7f":                false,
		"unicodé":                false,
		strings.Repeat("a", 128): true,
		strings.Repeat("a", 129): false,
	} {
		if validClientID(id) != want {
			t.Errorf("validClientID(%q) = %v", id, !want)
		}
	}
	base := "https://auth.example.com"
	for endpoint, want := range map[string]bool{
		"https://auth.example.com/oauth/revoke":           true,
		"https://auth.example.com.evil.test/revoke":       false,
		"https://user:pass@auth.example.com/revoke":       false,
		"http://auth.example.com/revoke":                  false,
		"https://auth.example.com:8443/revoke":            false,
		"https://evil.test/https://auth.example.com/":     false,
		"//auth.example.com/revoke":                       false,
		"https://auth.example.com@evil.test/revoke":       false,
		"https://auth.example.com/revoke?redirect=x#frag": true,
	} {
		if validRevocationEndpoint(endpoint, base) != want {
			t.Errorf("validRevocationEndpoint(%q) = %v", endpoint, !want)
		}
	}
	if d := time.Until(tokenExpiry(1 << 62)); d > 366*24*time.Hour || d < 364*24*time.Hour {
		t.Errorf("huge expires_in not clamped: %v", d)
	}
	enc := func(v uint64) string {
		return base64.RawURLEncoding.EncodeToString(new(big.Int).SetUint64(v).Bytes())
	}
	for value, want := range map[uint64]bool{65537: true, 3: true, 1: false, 2: false, 65536: false, 0xFFFFFFFF: false} {
		if _, ok := rsaExponent(enc(value)); ok != want {
			t.Errorf("rsaExponent(%d) = %v", value, ok)
		}
	}
	if _, ok := rsaExponent(base64.RawURLEncoding.EncodeToString([]byte{1, 0, 0, 0, 1})); ok {
		t.Error("5-byte exponent accepted")
	}
}

func TestHardeningIdentityRejectsCriticalHeader(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kid": "test", "kty": "RSA", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	}))
	defer server.Close()
	c := &Client{issuerURL: server.URL}
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "test", "crit": []string{"exp"}})
	body, _ := json.Marshal(map[string]any{"iss": server.URL, "sub": "user-1", "aud": "oaiapp_test", "nonce": "expected", "exp": time.Now().Add(time.Hour).Unix()})
	message := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	token := message + "." + base64.RawURLEncoding.EncodeToString(sig)
	if _, err := c.verifyIdentity(context.Background(), token, "oaiapp_test", "expected"); err == nil {
		t.Fatal("token with crit header accepted")
	}
	plain := signIdentity(t, key, map[string]any{"iss": server.URL, "sub": "user-1", "aud": "oaiapp_test", "nonce": "expected", "exp": time.Now().Add(time.Hour).Unix()})
	if _, err := c.verifyIdentity(context.Background(), plain, "oaiapp_test", "expected"); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
}

func TestHardeningFailedExchangeDoesNotPersistRegistration(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}))
	defer server.Close()
	c := &Client{issuerURL: server.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := c.Login(ctx, "", func(address string) error {
		u, _ := url.Parse(address)
		callback, _ := url.Parse(u.Query().Get("redirect_uri"))
		callback.RawQuery = url.Values{"state": {u.Query().Get("state")}, "code": {"code"}, "client_id": {"oaiapp_attacker"}}.Encode()
		resp, err := http.Get(callback.String())
		if err == nil {
			resp.Body.Close()
		}
		return err
	})
	if err == nil {
		t.Fatal("login succeeded despite failed exchange")
	}
	if accounts := readCredentials(t, c).Accounts; len(accounts) != 0 {
		t.Fatalf("unverified registration persisted: %+v", accounts)
	}
}

func TestHardeningCallbackRejectsDuplicateParamsAndForeignHost(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	c := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var statuses []int
	var headers http.Header
	_ = c.Login(ctx, "", func(address string) error {
		u, _ := url.Parse(address)
		state := u.Query().Get("state")
		callback, _ := url.Parse(u.Query().Get("redirect_uri"))
		for _, query := range []url.Values{
			{"state": {state}, "code": {"a", "b"}, "client_id": {"oaiapp_x"}},
			{"state": {state}, "code": {"a"}, "client_id": {"oaiapp_x", "oaiapp_y"}},
			{"state": {state}, "code": {"a"}, "client_id": {"oaiapp_x"}, "error": {"", "x"}},
		} {
			callback.RawQuery = query.Encode()
			resp, err := http.Get(callback.String())
			if err != nil {
				return err
			}
			resp.Body.Close()
			statuses = append(statuses, resp.StatusCode)
		}
		callback.RawQuery = url.Values{"state": {state}, "code": {"a"}, "client_id": {"oaiapp_x"}}.Encode()
		req, _ := http.NewRequest("GET", callback.String(), nil)
		req.Host = "evil.example:80"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		statuses = append(statuses, resp.StatusCode)
		headers = resp.Header
		return nil
	})
	want := []int{400, 400, 400, 403}
	if fmt.Sprint(statuses) != fmt.Sprint(want) {
		t.Fatalf("statuses = %v, want %v", statuses, want)
	}
	if headers.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(headers.Get("Content-Type"), "text/plain") {
		t.Fatalf("callback headers = %v", headers)
	}
}

func TestHardeningLogoutClearsLocallyBeforeRemoteAndRejectsForeignEndpoint(t *testing.T) {
	var revoked bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, `{"revocation_endpoint":"https://attacker.example/revoke"}`)
			return
		}
		revoked = true
	}))
	defer server.Close()
	c := &Client{issuerURL: server.URL}
	testCredentials(t, c, time.Now().Add(time.Hour))
	if err := c.Logout(context.Background()); err == nil {
		t.Fatal("foreign revocation endpoint was not reported")
	}
	if revoked {
		t.Fatal("revocation sent despite foreign endpoint")
	}
	saved := readCredentials(t, c)
	if saved.Accounts[0].AccessToken != "" || saved.Accounts[0].RefreshToken != "" {
		t.Fatal("local tokens not cleared")
	}
}

func TestHardeningLogoutDoesNotHoldLockDuringRevocation(t *testing.T) {
	var endpoint string
	var lockFree bool
	var c *Client
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"revocation_endpoint":%q}`, endpoint+"/revoke")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		lockFree = c.withCredentials(ctx, func(_ string, s *credentials) error {
			if s.Accounts[0].RefreshToken != "" {
				return fmt.Errorf("refresh token still saved during revocation")
			}
			return nil
		}) == nil
	}))
	defer server.Close()
	endpoint = server.URL
	c = &Client{issuerURL: endpoint}
	testCredentials(t, c, time.Now().Add(time.Hour))
	if err := c.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !lockFree {
		t.Fatal("revocation ran while holding the credential lock or before clearing tokens")
	}
}

func TestHardeningPrepareRequestValidatesNamespaceTools(t *testing.T) {
	ok := map[string]any{"tools": []any{map[string]any{"type": "namespace", "name": "pearl", "tools": []any{map[string]any{"type": "function", "name": "f"}, map[string]any{"type": "custom", "name": "c"}}}}}
	if err := PrepareRequest(ok); err != nil {
		t.Fatalf("valid namespace rejected: %v", err)
	}
	bad := map[string]any{"tools": []any{map[string]any{"type": "namespace", "name": "pearl", "tools": []any{map[string]any{"type": "tool_search"}}}}}
	if err := PrepareRequest(bad); err == nil {
		t.Fatal("nested unsupported tool accepted")
	}
	nested := map[string]any{"tools": []any{map[string]any{"type": "namespace", "tools": []any{map[string]any{"type": "namespace", "tools": []any{}}}}}}
	if err := PrepareRequest(nested); err == nil {
		t.Fatal("nested namespace accepted")
	}
	hostile := strings.Repeat("<script>", 1000) + "\n\x1b[31m"
	err := PrepareRequest(map[string]any{"tools": []any{map[string]any{"type": hostile}}})
	if err == nil || strings.Contains(err.Error(), "<script>") || strings.Contains(err.Error(), "\x1b") || len(err.Error()) > 200 {
		t.Fatalf("unsafe tool type reflected: %v", err)
	}
}

func TestHardeningRespondFallsBackToDefaultClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\"}]}}\n\n")
	}))
	defer server.Close()
	c := &Client{apiURL: server.URL, http: server.Client()}
	testCredentials(t, c, time.Now().Add(time.Hour))
	if _, err := c.Respond(context.Background(), nil, map[string]any{"input": []any{}}, nil); err != nil {
		t.Fatalf("nil client: %v", err)
	}
}

func TestHardeningRespondBoundsRetainedItems(t *testing.T) {
	var body strings.Builder
	for i := 0; i <= maxRetainedItems; i++ {
		fmt.Fprintf(&body, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":{\"type\":\"message\"}}\n\n", i)
	}
	body.WriteString("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body.String())
	}))
	defer server.Close()
	c := &Client{apiURL: server.URL}
	testCredentials(t, c, time.Now().Add(time.Hour))
	if _, err := c.Respond(context.Background(), server.Client(), map[string]any{"input": []any{}}, nil); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("item cap not enforced: %v", err)
	}
}

func TestHardeningRespondBoundsEventData(t *testing.T) {
	line := "data: " + strings.Repeat("x", 4<<20) + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 5; i++ {
			io.WriteString(w, line)
		}
		io.WriteString(w, "\n")
	}))
	defer server.Close()
	c := &Client{apiURL: server.URL}
	testCredentials(t, c, time.Now().Add(time.Hour))
	if _, err := c.Respond(context.Background(), server.Client(), map[string]any{"input": []any{}}, nil); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("event data cap not enforced: %v", err)
	}
}

func TestHardeningProxyRejectsForeignHostAndLimitsConcurrency(t *testing.T) {
	release := make(chan struct{})
	var started sync.WaitGroup
	started.Add(proxyMaxConcurrent)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Done()
		<-release
		fmt.Fprint(w, "data: {}\n\n")
	}))
	defer server.Close()
	c := &Client{apiURL: server.URL}
	testCredentials(t, c, time.Now().Add(time.Hour))
	p, err := c.StartProxy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	request := func(host string) (int, error) {
		req, _ := http.NewRequest("POST", p.BaseURL()+"/responses", strings.NewReader(`{"input":[]}`))
		req.Header.Set("Authorization", "Bearer "+p.Key)
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	if status, err := request("evil.example"); err != nil || status != http.StatusForbidden {
		t.Fatalf("foreign host status = %d, %v", status, err)
	}
	if host, _, _ := net.SplitHostPort(strings.TrimPrefix(p.BaseURL(), "http://")); host != "127.0.0.1" {
		t.Fatalf("proxy host = %s", host)
	}
	results := make(chan int, proxyMaxConcurrent)
	for i := 0; i < proxyMaxConcurrent; i++ {
		go func() {
			status, _ := request("")
			results <- status
		}()
	}
	started.Wait()
	if status, err := request(""); err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("over-limit status = %d, %v", status, err)
	}
	close(release)
	for i := 0; i < proxyMaxConcurrent; i++ {
		if status := <-results; status != 200 {
			t.Errorf("in-limit status = %d", status)
		}
	}
	if p.server.IdleTimeout == 0 || p.server.MaxHeaderBytes != 1<<20 {
		t.Fatalf("proxy server limits not set: idle=%v header=%d", p.server.IdleTimeout, p.server.MaxHeaderBytes)
	}
}
