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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// loginWithCallback runs Login and delivers the callback built by mutate.
func loginWithCallback(t *testing.T, c *Client, mutate func(callback *url.URL, q url.Values) *http.Request) (int, http.Header, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var status int
	var header http.Header
	err := c.Login(ctx, "", func(address string) error {
		u, _ := url.Parse(address)
		callback, _ := url.Parse(u.Query().Get("redirect_uri"))
		q := url.Values{"state": {u.Query().Get("state")}, "code": {"code"}, "client_id": {"oaiapp_new"}}
		req := mutate(callback, q)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		status, header = resp.StatusCode, resp.Header
		if resp.StatusCode != http.StatusOK {
			// The callback was rejected, so no result will arrive; end the login.
			return fmt.Errorf("callback rejected with HTTP %d", resp.StatusCode)
		}
		return nil
	})
	return status, header, err
}

func TestSecurityCallbackRejectsHostMismatchAndDuplicateParameters(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		mutate func(*url.URL, url.Values) *http.Request
	}{
		{"host", http.StatusForbidden, func(callback *url.URL, q url.Values) *http.Request {
			callback.RawQuery = q.Encode()
			req, _ := http.NewRequest("GET", callback.String(), nil)
			req.Host = "evil.example:80"
			return req
		}},
		{"code", http.StatusBadRequest, func(callback *url.URL, q url.Values) *http.Request {
			q.Add("code", "second")
			callback.RawQuery = q.Encode()
			req, _ := http.NewRequest("GET", callback.String(), nil)
			return req
		}},
		{"client_id", http.StatusBadRequest, func(callback *url.URL, q url.Values) *http.Request {
			q.Add("client_id", "oaiapp_other")
			callback.RawQuery = q.Encode()
			req, _ := http.NewRequest("GET", callback.String(), nil)
			return req
		}},
		{"error", http.StatusBadRequest, func(callback *url.URL, q url.Values) *http.Request {
			q.Add("error", "a")
			q.Add("error", "b")
			callback.RawQuery = q.Encode()
			req, _ := http.NewRequest("GET", callback.String(), nil)
			return req
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
			c := NewClient()
			status, header, err := loginWithCallback(t, c, test.mutate)
			if status != test.status {
				t.Fatalf("callback status = %d, want %d (login error: %v)", status, test.status, err)
			}
			if test.name == "host" && header.Get("X-Content-Type-Options") != "nosniff" {
				t.Error("callback response is missing nosniff")
			}
			if err == nil {
				t.Fatal("login succeeded after a rejected callback")
			}
		})
	}
}

func TestSecurityCallbackSetsSafeResponseHeaders(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	_, header, err := loginWithCallback(t, NewClient(), func(callback *url.URL, q url.Values) *http.Request {
		q.Set("error", "access_denied")
		callback.RawQuery = q.Encode()
		req, _ := http.NewRequest("GET", callback.String(), nil)
		return req
	})
	if header.Get("Content-Type") != "text/plain; charset=utf-8" || header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("callback headers = %v (login error: %v)", header, err)
	}
}

func TestSecurityLoginDoesNotPersistRegistrationBeforeVerifiedExchange(t *testing.T) {
	for _, test := range []struct{ name, clientID string }{
		{"exchange failure", "oaiapp_new"},
		{"invalid client id", "oaiapp new\x01"},
		{"oversized client id", strings.Repeat("a", 129)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
			var exchanges atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				exchanges.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"invalid_grant"}`)
			}))
			defer server.Close()
			c := &Client{issuerURL: server.URL}
			_, _, err := loginWithCallback(t, c, func(callback *url.URL, q url.Values) *http.Request {
				q.Set("client_id", test.clientID)
				callback.RawQuery = q.Encode()
				req, _ := http.NewRequest("GET", callback.String(), nil)
				return req
			})
			if err == nil {
				t.Fatal("login succeeded")
			}
			if accounts := readCredentials(t, c).Accounts; len(accounts) != 0 {
				t.Fatalf("unverified registration persisted: %+v", accounts)
			}
			if test.name != "exchange failure" && exchanges.Load() != 0 {
				t.Fatal("invalid client ID reached the token endpoint")
			}
		})
	}
}

func TestSecurityIDTokenIsNotPersisted(t *testing.T) {
	c := NewClient()
	testCredentials(t, c, time.Now().Add(time.Hour))
	if err := c.withCredentials(context.Background(), func(dir string, s *credentials) error {
		s.Accounts[0].IDToken = "id-token-secret"
		return saveCredentials(dir, s)
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv("PEARL_CONFIG_DIR"), "chatgpt.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "id-token-secret") || strings.Contains(string(data), "id_token") {
		t.Fatal("ID token was written to disk")
	}
}

func TestSecurityCredentialsRejectInsecureFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions and O_NOFOLLOW are Unix-only")
	}
	t.Run("permissions", func(t *testing.T) {
		c := NewClient()
		testCredentials(t, c, time.Now().Add(time.Hour))
		path := filepath.Join(os.Getenv("PEARL_CONFIG_DIR"), "chatgpt.json")
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := c.AccessToken(context.Background()); err == nil || !strings.Contains(err.Error(), "insecure permissions") {
			t.Fatalf("world-readable credentials accepted: %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		c := NewClient()
		testCredentials(t, c, time.Now().Add(time.Hour))
		dir := os.Getenv("PEARL_CONFIG_DIR")
		target := filepath.Join(t.TempDir(), "other.json")
		data, _ := os.ReadFile(filepath.Join(dir, "chatgpt.json"))
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(dir, "chatgpt.json"))
		if err := os.Symlink(target, filepath.Join(dir, "chatgpt.json")); err != nil {
			t.Skip(err)
		}
		if _, err := c.AccessToken(context.Background()); err == nil {
			t.Fatal("symlinked credentials accepted")
		}
	})
	t.Run("lock symlink", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("PEARL_CONFIG_DIR", dir)
		target := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(target, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "chatgpt.lock")); err != nil {
			t.Skip(err)
		}
		if _, err := NewClient().Accounts(context.Background()); err == nil {
			t.Fatal("symlinked lock accepted")
		}
		if info, _ := os.Stat(target); info.Mode().Perm() != 0o644 {
			t.Fatal("lock chmod followed the symlink")
		}
	})
	t.Run("oversized", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("PEARL_CONFIG_DIR", dir)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		big := `{"ext_agent_host_id":"` + strings.Repeat("a", maxCredentialsBytes) + `"}`
		if err := os.WriteFile(filepath.Join(dir, "chatgpt.json"), []byte(big), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewClient().Accounts(context.Background()); err == nil {
			t.Fatal("oversized credentials accepted")
		}
	})
}

func TestSecuritySaveCredentialsLeavesNoTemporaryFiles(t *testing.T) {
	c := NewClient()
	testCredentials(t, c, time.Now().Add(time.Hour))
	entries, err := os.ReadDir(os.Getenv("PEARL_CONFIG_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".chatgpt-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestSecurityRevocationEndpointMustMatchIssuer(t *testing.T) {
	for endpoint, want := range map[string]bool{
		"https://auth.openai.com/oauth/revoke":          true,
		"https://auth.openai.com.evil.example/revoke":   false,
		"https://user:pass@auth.openai.com/revoke":      false,
		"http://auth.openai.com/revoke":                 false,
		"https://auth.openai.com:8443/revoke":           false,
		"//evil.example/revoke":                         false,
		"https://auth.openai.com@evil.example/revoke":   false,
		"https://auth.openai.com\\@evil.example/revoke": false,
	} {
		if got := validRevocationEndpoint(endpoint, "https://auth.openai.com"); got != want {
			t.Errorf("validRevocationEndpoint(%q) = %v, want %v", endpoint, got, want)
		}
	}
}

func TestSecurityLogoutClearsLocallyBeforeRevokingOutsideLock(t *testing.T) {
	var endpoint string
	var lockFree atomic.Bool
	var client *Client
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"revocation_endpoint":%q}`, endpoint+"/revoke")
			return
		}
		// The credential lock must be free and tokens already cleared.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.withCredentials(ctx, func(_ string, s *credentials) error {
			lockFree.Store(s.Accounts[0].RefreshToken == "")
			return nil
		})
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	endpoint = server.URL
	client = &Client{issuerURL: endpoint}
	testCredentials(t, client, time.Now().Add(time.Hour))
	err := client.Logout(context.Background())
	if err == nil || !strings.Contains(err.Error(), "signed out locally") {
		t.Fatalf("logout error = %v", err)
	}
	if !lockFree.Load() {
		t.Fatal("revocation ran while holding the lock or before clearing tokens")
	}
	if saved := readCredentials(t, client); saved.Accounts[0].RefreshToken != "" || saved.Accounts[0].AccessToken != "" {
		t.Fatal("logout did not clear local tokens")
	}
}

func TestSecurityProxyRejectsHostMismatchAndBoundsConcurrency(t *testing.T) {
	release := make(chan struct{})
	var arrived atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		<-release
		fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer server.Close()
	c := &Client{apiURL: server.URL}
	testCredentials(t, c, time.Now().Add(time.Hour))
	p, err := c.StartProxy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	newRequest := func() *http.Request {
		req, _ := http.NewRequest("POST", p.BaseURL()+"/responses", strings.NewReader(`{"input":[]}`))
		req.Header.Set("Authorization", "Bearer "+p.Key)
		return req
	}
	req := newRequest()
	req.Host = "attacker.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("host mismatch status = %d", resp.StatusCode)
	}

	var wg sync.WaitGroup
	for range proxyMaxConcurrent {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.DefaultClient.Do(newRequest())
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for arrived.Load() < proxyMaxConcurrent && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	resp, err = http.DefaultClient.Do(newRequest())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	close(release)
	wg.Wait()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-limit status = %d, want 429", resp.StatusCode)
	}
}

func TestSecurityPrepareRequestValidatesNamespaceTools(t *testing.T) {
	ok := map[string]any{"tools": []any{map[string]any{"type": "namespace", "name": "pearl", "tools": []any{map[string]any{"type": "function", "name": "a"}, map[string]any{"type": "custom", "name": "b"}}}}}
	if err := PrepareRequest(ok); err != nil {
		t.Fatalf("valid namespace rejected: %v", err)
	}
	for _, nested := range []any{
		[]any{map[string]any{"type": "tool_search"}},
		[]any{map[string]any{"type": "namespace", "tools": []any{}}},
		[]any{"not-an-object"},
		"not-a-list",
	} {
		payload := map[string]any{"tools": []any{map[string]any{"type": "namespace", "tools": nested}}}
		if err := PrepareRequest(payload); err == nil {
			t.Errorf("namespace with %v accepted", nested)
		}
	}
	evil := strings.Repeat("<script>", 1000)
	err := PrepareRequest(map[string]any{"tools": []any{map[string]any{"type": evil}}})
	if err == nil || strings.Contains(err.Error(), "<script>") || len(err.Error()) > 200 {
		t.Fatalf("unsafe tool type reflected: %v", err)
	}
}

func TestSecurityRespondBoundsStreamAndHandlesNilClient(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}))
	defer server.Close()
	c := &Client{apiURL: server.URL, http: server.Client()}
	testCredentials(t, c, time.Now().Add(time.Hour))

	body = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{}]}}\n\n"
	if _, err := c.Respond(context.Background(), nil, map[string]any{"input": []any{}}, nil); err != nil {
		t.Fatalf("nil client: %v", err)
	}

	var items strings.Builder
	for i := 0; i <= maxRetainedItems; i++ {
		fmt.Fprintf(&items, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":{}}\n\n", i)
	}
	body = items.String()
	if _, err := c.Respond(context.Background(), nil, map[string]any{"input": []any{}}, nil); err == nil || !strings.Contains(err.Error(), "too many output items") {
		t.Fatalf("item cap: %v", err)
	}

	line := "data: " + strings.Repeat("x", 4<<20) + "\n"
	body = strings.Repeat(line, 5) + "\n"
	if _, err := c.Respond(context.Background(), nil, map[string]any{"input": []any{}}, nil); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("event cap: %v", err)
	}
}

func signWithHeader(t *testing.T, key *rsa.PrivateKey, header map[string]any, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(header)
	body, _ := json.Marshal(claims)
	message := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return message + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestSecurityIdentityRejectsCritAndWeakExponent(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	exponent := big.NewInt(int64(key.E)).Bytes()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kid": "test", "kty": "RSA", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(exponent)}}})
	}))
	defer server.Close()
	c := &Client{issuerURL: server.URL}
	claims := map[string]any{"iss": server.URL, "sub": "user-1", "aud": "oaiapp_test", "nonce": "expected", "exp": time.Now().Add(time.Hour).Unix()}

	if _, err := c.verifyIdentity(context.Background(), signIdentity(t, key, claims), "oaiapp_test", "expected"); err != nil {
		t.Fatalf("valid identity rejected: %v", err)
	}
	crit := signWithHeader(t, key, map[string]any{"alg": "RS256", "kid": "test", "crit": []string{"exp"}}, claims)
	if _, err := c.verifyIdentity(context.Background(), crit, "oaiapp_test", "expected"); err == nil {
		t.Fatal("token with crit header accepted")
	}
	if _, err := c.verifyIdentity(context.Background(), signIdentity(t, key, claims), "oaiapp_test", ""); err == nil {
		t.Fatal("empty expected nonce accepted")
	}
	for _, e := range [][]byte{{1}, {2}, {0, 1, 0, 0}, {0xff, 0xff, 0xff, 0xff}, {}} {
		if _, ok := rsaExponent(base64.RawURLEncoding.EncodeToString(e)); ok {
			t.Errorf("exponent %x accepted", e)
		}
	}
	if v, ok := rsaExponent(base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1})); !ok || v != 65537 {
		t.Fatalf("65537 = %d, %v", v, ok)
	}
}

func TestSecurityTokenLifetimeIsClamped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(tokenResponse{AccessToken: "a", RefreshToken: "r", TokenType: "Bearer", ExpiresIn: 1 << 62})
	}))
	defer server.Close()
	c := &Client{issuerURL: server.URL}
	token, err := c.exchange(context.Background(), url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	if token.ExpiresIn != maxTokenLifetimeSeconds {
		t.Fatalf("expires_in = %d", token.ExpiresIn)
	}
	expiry := tokenExpiry(1 << 62)
	if expiry.Before(time.Now()) || expiry.After(time.Now().Add(366*24*time.Hour)) {
		t.Fatalf("expiry = %v", expiry)
	}
}
