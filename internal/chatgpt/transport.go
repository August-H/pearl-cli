package chatgpt

import (
	"context"
	"io"
	"net/http"
	"sync"

	"github.com/klauspost/compress/zstd"
)

var requestEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
})

func compressRequest(body []byte) []byte {
	if len(body) < 1024 {
		return nil
	}
	encoder, err := requestEncoder()
	if err != nil {
		return nil
	}
	compressed := encoder.EncodeAll(body, nil)
	if len(compressed)+32 >= len(body) || len(body) > 100*len(compressed) {
		return nil
	}
	return compressed
}

// net/http can keep the request (including Body and GetBody) for the entire
// response stream. Release each upload when the transport closes it, and the
// replay source when Do returns. A transport can still be reading an upload
// concurrently with either close.
type responseUpload struct {
	mu   sync.Mutex
	data []byte
}

func (b *responseUpload) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	if len(b.data) == 0 {
		b.data = nil
	}
	return n, nil
}

func (b *responseUpload) Close() error {
	b.mu.Lock()
	b.data = nil
	b.mu.Unlock()
	return nil
}

func (b *responseUpload) getBody() (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data == nil {
		return nil, http.ErrBodyReadAfterClose
	}
	return &responseUpload{data: b.data}, nil
}

func (c *Client) postResponses(ctx context.Context, client *http.Client, token string, body []byte) (*http.Response, error) {
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	send := func(data []byte, encoding string) (*http.Response, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL()+"/responses", &responseUpload{data: data})
		if err != nil {
			return nil, err
		}
		replay := &responseUpload{data: data}
		defer replay.Close()
		request.GetBody = replay.getBody
		request.ContentLength = int64(len(data))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "text/event-stream")
		if encoding != "" {
			request.Header.Set("Content-Encoding", encoding)
		}
		return copyClient.Do(request)
	}
	if compressed := compressRequest(body); compressed != nil {
		response, err := send(compressed, "zstd")
		if err != nil || response.StatusCode != http.StatusUnsupportedMediaType {
			return response, err
		}
		response.Body.Close()
	}
	return send(body, "")
}
