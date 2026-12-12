package chatgpt

import (
	"bytes"
	"context"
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

func (c *Client) postResponses(ctx context.Context, client *http.Client, token string, body []byte) (*http.Response, error) {
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	send := func(data []byte, encoding string) (*http.Response, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL()+"/responses", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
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
