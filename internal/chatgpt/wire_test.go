package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

type meteredConn struct {
	net.Conn
	sent, received *atomic.Int64
}

func (conn meteredConn) Write(data []byte) (int, error) {
	size, err := conn.Conn.Write(data)
	conn.sent.Add(int64(size))
	return size, err
}

func (conn meteredConn) Read(data []byte) (int, error) {
	size, err := conn.Conn.Read(data)
	conn.received.Add(int64(size))
	return size, err
}

func TestResponsesWireBytes(t *testing.T) {
	source, err := os.ReadFile("client.go")
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"model": "account-model", "input": []any{
		map[string]string{"role": "user", "content": "Review the sign-in code."},
		map[string]string{"type": "function_call", "call_id": "call_1", "name": "read_file", "arguments": `{"path":"client.go"}`},
		map[string]string{"type": "function_call_output", "call_id": "call_1", "output": string(source)},
	}}
	if err := PrepareRequest(payload); err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	stream := strings.Repeat("data: {\"type\":\"response.output_text.delta\",\"delta\":\"word\"}\n\n", 64) +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Content-Encoding") != "zstd" || request.Header.Get("Authorization") != "Bearer access-secret" {
			t.Error("missing compression or authentication")
		}
		decoder, err := zstd.NewReader(request.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer decoder.Close()
		body, err := io.ReadAll(decoder)
		if err != nil || !bytes.Equal(body, plain) {
			t.Errorf("upstream request changed: %v", err)
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, stream)
	}))
	defer server.Close()
	var sent, received atomic.Int64
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return meteredConn{conn, &sent, &received}, nil
	}}
	defer transport.CloseIdleConnections()
	client := &Client{apiURL: server.URL, http: &http.Client{Transport: transport}}
	testCredentials(t, client, time.Now().Add(time.Hour))
	var answer strings.Builder
	_, err = client.Respond(t.Context(), nil, payload, func(_, value string) error {
		_, err := answer.WriteString(value)
		return err
	})
	if err != nil || answer.String() != strings.Repeat("word", 64) {
		t.Fatalf("stream changed: %v", err)
	}
	checkBytes := func(path string) {
		upload, download := sent.Swap(0), received.Swap(0)
		t.Logf("%s HTTP bytes: sent=%d received=%d total=%d", path, upload, download, upload+download)
		if upload == 0 || download == 0 || 2*(upload+download) > int64(len(plain)+len(stream)) {
			t.Errorf("%s: expected at least 50%% savings over plain bodies alone", path)
		}
	}
	checkBytes("agent")
	proxy, err := client.StartProxy(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	request, err := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/responses", bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+proxy.Key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || string(data) != stream {
		t.Fatalf("proxy stream changed: %v", err)
	}
	checkBytes("proxy upstream")
}

func TestResponsesCompressionFallback(t *testing.T) {
	if compressRequest([]byte(`{"input":"hello"}`)) != nil || compressRequest(make([]byte, 1<<20)) != nil {
		t.Fatal("small or over-ratio request should stay plain")
	}
	body := bytes.Repeat([]byte(`{"role":"user","content":"hello"}`), 64)
	for _, status := range []int{400, 415, 429, 500} {
		calls := 0
		client := &http.Client{Transport: recoveryTransport(func(request *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				if request.Header.Get("Content-Encoding") != "zstd" {
					t.Fatal("expected compressed request")
				}
			} else {
				data, err := io.ReadAll(request.Body)
				if err != nil || !bytes.Equal(data, body) || request.Header.Get("Content-Encoding") != "" {
					t.Fatal("fallback did not restore original JSON")
				}
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}
		response, err := NewClient().postResponses(t.Context(), client, "test", body)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		want := 1
		if status == 415 {
			want = 2
		}
		if calls != want || response.StatusCode != status {
			t.Fatalf("status %d: got %d requests, want %d", status, calls, want)
		}
	}
}

func TestResponsesUploadReplayLifetime(t *testing.T) {
	const body = `{"input":"hello"}`
	var inFlight io.ReadCloser
	client := &http.Client{Transport: recoveryTransport(func(r *http.Request) (*http.Response, error) {
		if r.ContentLength != int64(len(body)) {
			t.Fatalf("Content-Length = %d", r.ContentLength)
		}
		// The transport can close the first attempt before requesting a retry.
		r.Body.Close()
		retry, err := r.GetBody()
		if err != nil {
			t.Fatal(err)
		}
		inFlight = retry
		return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
	})}
	resp, err := NewClient().postResponses(t.Context(), client, "test", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	defer inFlight.Close()
	// An upload already in progress remains readable even after Do returns.
	data, err := io.ReadAll(inFlight)
	if err != nil || string(data) != body {
		t.Fatalf("replayed %q, err = %v", data, err)
	}
	if _, err := resp.Request.GetBody(); err != http.ErrBodyReadAfterClose {
		t.Fatalf("upload still available after receiving headers, err = %v", err)
	}
}
