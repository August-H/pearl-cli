package daemon

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
)

func writeJobStream(writer http.ResponseWriter, request *http.Request, details jobDetailsResponse, transcript string) {
	var output io.Writer = writer
	writer.Header().Add("Vary", "Accept-Encoding")
	if acceptsGzip(request) {
		writer.Header().Set("Content-Encoding", "gzip")
		compressed := gzip.NewWriter(writer)
		defer compressed.Close()
		output = compressed
	}
	stream := multipart.NewWriter(output)
	writer.Header().Set("Content-Type", "multipart/mixed; boundary="+stream.Boundary())
	header := textproto.MIMEHeader{"Content-Type": {"application/json"}}
	metadata, err := stream.CreatePart(header)
	if err != nil || json.NewEncoder(metadata).Encode(details) != nil {
		return
	}
	content, err := stream.CreatePart(header)
	if err != nil {
		return
	}
	if _, err := io.Copy(content, struct{ io.Reader }{strings.NewReader(transcript)}); err == nil {
		_ = stream.Close()
	}
}

func acceptsGzip(request *http.Request) bool {
	for _, encoding := range strings.Split(request.Header.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
			return true
		}
	}
	return false
}

func writeSnapshot(writer http.ResponseWriter, request *http.Request, value any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(value); err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	if body.Len() >= 512 {
		writer.Header().Add("Vary", "Accept-Encoding")
		digest := sha256.Sum256(body.Bytes())
		tag := fmt.Sprintf(`W/"%x"`, digest[:16])
		writer.Header().Set("ETag", tag)
		if request.Header.Get("If-None-Match") == tag {
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		if acceptsGzip(request) {
			writer.Header().Set("Content-Encoding", "gzip")
			compressed := gzip.NewWriter(writer)
			_, _ = body.WriteTo(compressed)
			_ = compressed.Close()
			return
		}
	}
	_, _ = body.WriteTo(writer)
}
