package provider

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
)

const (
	// MaxResponseBodyBytes is the default upper bound for non-streaming HTTP response bodies (32 MiB).
	MaxResponseBodyBytes int64 = 32 << 20

	// MaxErrorBodyBytes bounds how much of an upstream error body is read for diagnostics (16 KiB).
	MaxErrorBodyBytes int64 = 16 << 10

	// MaxErrorSnippetBytes bounds how much of an upstream error message is included in returned errors.
	MaxErrorSnippetBytes = 512

	// InitialSSEScannerBytes is the initial buffer size for SSE scanning (64 KiB).
	InitialSSEScannerBytes = 64 << 10

	// MaxSSEScannerBytes is the maximum single SSE line size (4 MiB) so large tool calls never trigger bufio.ErrTooLong.
	MaxSSEScannerBytes = 4 << 20
)

// NewTransport creates a tuned HTTP transport suitable for high-concurrency LLM provider calls.
func NewTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
}

// NewHTTPClient returns a tuned *http.Client without a flat total timeout.
// Callers should enforce request deadlines via context.Context.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport: NewTransport(60 * time.Second),
	}
}

// NewStreamHTTPClient returns a tuned *http.Client for long-lived streaming responses
// with a generous response header timeout and no flat total request timeout.
func NewStreamHTTPClient() *http.Client {
	return &http.Client{
		Transport: NewTransport(120 * time.Second),
	}
}

// ReadBoundedBody reads at most maxBytes from r. If maxBytes <= 0, MaxResponseBodyBytes is used.
// If the stream exceeds maxBytes, an error is returned (fail-closed).
func ReadBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("response reader is nil")
	}
	if maxBytes <= 0 {
		maxBytes = MaxResponseBodyBytes
	}
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeded limit of %d bytes", maxBytes)
	}
	return data, nil
}

// DrainAndClose drains a bounded remainder of body and closes it so HTTP keep-alive connections can be reused.
func DrainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, MaxErrorBodyBytes))
	_ = body.Close()
}

// CheckHTTPStatus verifies a 2xx HTTP status code. For non-2xx responses it reads a bounded
// error snippet (without logging raw payloads) and returns a structured error.
// HTTP 429 errors always include the "quota" keyword for circuit-breaker / cooldown handling.
func CheckHTTPStatus(resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("nil HTTP response")
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}

	raw, _ := ReadBoundedBody(resp.Body, MaxErrorBodyBytes)
	snippet := extractErrorSnippet(raw)

	if resp.StatusCode == http.StatusTooManyRequests {
		if snippet != "" {
			return fmt.Errorf("quota exceeded (status %d): %s", resp.StatusCode, snippet)
		}
		return fmt.Errorf("quota exceeded (status %d)", resp.StatusCode)
	}

	if snippet != "" {
		return fmt.Errorf("unexpected status code: %d: %s", resp.StatusCode, snippet)
	}
	return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
}

func extractErrorSnippet(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}

	// Prefer structured error messages from common JSON error envelopes.
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil {
		if len(envelope.Error) > 0 {
			var errObj struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    any    `json:"code"`
			}
			if err := json.Unmarshal(envelope.Error, &errObj); err == nil && errObj.Message != "" {
				return sanitizeSnippet(errObj.Message)
			}
			var errStr string
			if err := json.Unmarshal(envelope.Error, &errStr); err == nil && errStr != "" {
				return sanitizeSnippet(errStr)
			}
		}
		if envelope.Message != "" {
			return sanitizeSnippet(envelope.Message)
		}
		if envelope.Detail != "" {
			return sanitizeSnippet(envelope.Detail)
		}
	}

	return sanitizeSnippet(trimmed)
}

func sanitizeSnippet(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) > MaxErrorSnippetBytes {
		return s[:MaxErrorSnippetBytes] + "..."
	}
	return s
}

// NewSSEScanner returns a *bufio.Scanner configured with a 4 MiB maximum token size
// so large JSON or tool-call SSE events do not fail with bufio.ErrTooLong.
func NewSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, InitialSSEScannerBytes), MaxSSEScannerBytes)
	return scanner
}

// StreamOpenAICompatibleSSE reads an OpenAI-compatible Server-Sent Events stream from body,
// emits parsed chunks onto respCh, reports stream errors onto errCh, and always closes body.
func StreamOpenAICompatibleSSE(
	ctx context.Context,
	body io.ReadCloser,
	respCh chan<- *openai.ChatCompletionStreamResponse,
	errCh chan<- error,
) {
	if body == nil {
		select {
		case errCh <- fmt.Errorf("nil stream body"):
		default:
		}
		return
	}
	defer func() { _ = body.Close() }()

	scanner := NewSSEScanner(body)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}

		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}

		var data string
		switch {
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimPrefix(line, "data:")
		default:
			// Ignore SSE control fields (event:, id:, retry:).
			continue
		}

		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			return
		}

		var streamResponse openai.ChatCompletionStreamResponse
		if err := json.Unmarshal([]byte(data), &streamResponse); err != nil {
			// Skip malformed chunks cleanly without logging raw payloads.
			continue
		}

		// Surface inline SSE error frames (e.g., {"error":{"message":"..."}}) cleanly.
		if len(streamResponse.Choices) == 0 && streamResponse.Usage == nil && streamResponse.Id == "" {
			if msg := extractSSEInlineError([]byte(data)); msg != "" {
				select {
				case errCh <- fmt.Errorf("upstream stream error: %s", msg):
				default:
				}
				return
			}
		}

		select {
		case respCh <- &streamResponse:
		case <-ctx.Done():
			return
		}
	}

	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		select {
		case errCh <- fmt.Errorf("error reading stream: %w", err):
		default:
		}
	}
}

func extractSSEInlineError(raw []byte) string {
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Error) == 0 || string(envelope.Error) == "null" {
		return ""
	}
	return extractErrorSnippet(raw)
}

// WriteAudioFormFile validates and writes real binary audio bytes to a multipart form field.
// It fails closed with a clear validation error if audioData is empty.
func WriteAudioFormFile(
	writer *multipart.Writer,
	fieldName string,
	filename string,
	fallbackFile string,
	contentType string,
	audioData []byte,
) error {
	if len(audioData) == 0 {
		return fmt.Errorf("audio data is required")
	}

	resolvedName := strings.TrimSpace(filename)
	if resolvedName == "" {
		resolvedName = strings.TrimSpace(fallbackFile)
	}
	if resolvedName != "" {
		resolvedName = filepath.Base(resolvedName)
	}
	if resolvedName == "" || resolvedName == "." || resolvedName == "/" || resolvedName == ".." {
		resolvedName = "audio.wav"
	}
	resolvedName = sanitizeHeaderParam(resolvedName)
	safeField := sanitizeHeaderParam(fieldName)

	var (
		part io.Writer
		err  error
	)
	if ct := sanitizeHeaderParam(strings.TrimSpace(contentType)); ct != "" {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, safeField, resolvedName))
		header.Set("Content-Type", ct)
		part, err = writer.CreatePart(header)
	} else {
		part, err = writer.CreateFormFile(safeField, resolvedName)
	}
	if err != nil {
		return fmt.Errorf("failed to create audio form part: %w", err)
	}
	if _, err := part.Write(audioData); err != nil {
		return fmt.Errorf("failed to write audio data: %w", err)
	}
	return nil
}

func sanitizeHeaderParam(s string) string {
	replacer := strings.NewReplacer(`\`, "_", `"`, "_", "\r", "", "\n", "")
	return replacer.Replace(s)
}

// ValidatePathSegmentID ensures an identifier used in URL paths is non-empty and safe from traversal.
func ValidatePathSegmentID(id string, label string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if id == "." || id == ".." || strings.ContainsAny(id, "/\\\r\n") {
		return fmt.Errorf("invalid %s", label)
	}
	return nil
}
