package kaizen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type httpClient struct {
	mu         sync.Mutex // guards baseURL, apiKey and tokens. Nobody does I/O under it.
	baseURL    string
	apiKey     string
	tokens     tokenCache // of the tenant handles
	httpClient *http.Client
}

func newHTTPClient(baseURL, apiKey string, timeout time.Duration) *httpClient {
	return &httpClient{
		baseURL: baseURL,
		apiKey:  apiKey,
		tokens:  newTokenCache(),
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: sdkTransport{},
		},
	}
}

// sdkTransport refuses every redirect, for every call of the SDK, before
// http.Client reads the Location header. A hook of http.Client comes too late: for
// a Location that it cannot parse, the client returns an error with its text.
//
// It sends through http.DefaultTransport and looks that up for each request, so a
// process that replaces the default transport sees every request of the SDK.
type sdkTransport struct {
	next http.RoundTripper // nil is http.DefaultTransport. Set by tests.
}

func (t sdkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)
	if err != nil || resp.StatusCode < 300 || resp.StatusCode > 399 {
		return resp, err
	}
	if resp.Body != nil {
		_ = resp.Body.Close() // unread
	}
	return nil, &redirectError{status: resp.StatusCode}
}

// redirectError says that the API answered with a redirect. It holds the status
// and nothing else of the response.
type redirectError struct{ status int }

func (e *redirectError) Error() string {
	return "The API answered with a redirect, and this SDK follows none."
}

// refusedRedirect returns the redirectError in an error of http.Client, or nil.
func refusedRedirect(err error) *redirectError {
	var refused *redirectError
	errors.As(err, &refused)
	return refused
}

func (c *httpClient) request(ctx context.Context, method, path string, body interface{}) ([]byte, error) {
	return c.requestWithHeaders(ctx, method, path, body, nil)
}

// requestWithHeaders is identical to request but lets callers set extra request
// headers (e.g., Idempotency-Key on the Akuma clarification consume path).
// Empty values are skipped so callers can pass unconditional maps.
func (c *httpClient) requestWithHeaders(ctx context.Context, method, path string, body interface{}, headers map[string]string) ([]byte, error) {
	return c.doRequest(ctx, method, path, body, headers, false)
}

func (c *httpClient) deleteNoContent(ctx context.Context, path string) error {
	_, err := c.doRequest(ctx, http.MethodDelete, path, nil, nil, true)
	return err
}

func (c *httpClient) doRequest(ctx context.Context, method, path string, body interface{}, headers map[string]string, expectNoContent bool) ([]byte, error) {
	var bodyReader io.Reader
	if body != nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		switch body.(type) {
		case *AkumaCheckConfirmedDecodeRequest, *policyReplayBody, *policyReplayBundleBody:
			// HTML escapes can push a valid body past the size limit of these routes.
			enc.SetEscapeHTML(false)
		}
		if err := enc.Encode(body); err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		// Keep the previous compact wire format without Encoder's trailing newline.
		bodyReader = bytes.NewReader(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	}

	baseURL, apiKey := c.snapshotConfig()
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", fmt.Sprintf("kaizen-go/%s", Version))
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range headers {
		if strings.TrimSpace(v) == "" {
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if refused := refusedRedirect(err); refused != nil {
			return nil, &KaizenError{Message: refused.Error(), Status: refused.status} // wraps nothing
		}
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	requestID := resp.Header.Get("X-Request-ID")

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, &AuthError{
			KaizenError{
				Message:   parseAPIErrorMessage(resp.StatusCode, respBody),
				Status:    http.StatusUnauthorized,
				Code:      "AUTH_ERROR",
				RequestID: requestID,
				Data:      parseAPIErrorData(respBody),
			},
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := 0
		if raw := resp.Header.Get("Retry-After"); raw != "" {
			if parsed, parseErr := strconv.Atoi(raw); parseErr == nil {
				retryAfter = parsed
			}
		}
		return nil, &RateLimitError{
			KaizenError: KaizenError{
				Message:   parseAPIErrorMessage(resp.StatusCode, respBody),
				Status:    http.StatusTooManyRequests,
				Code:      "RATE_LIMIT",
				RequestID: requestID,
				Data:      parseAPIErrorData(respBody),
			},
			RetryAfter: retryAfter,
		}
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &KaizenError{
			Message:   parseAPIErrorMessage(resp.StatusCode, respBody),
			Status:    resp.StatusCode,
			RequestID: requestID,
			Data:      parseAPIErrorData(respBody),
		}
	}

	if expectNoContent && (resp.StatusCode != http.StatusNoContent || len(respBody) != 0) {
		return nil, &KaizenError{
			Message: "expected HTTP 204 with an empty body", Status: resp.StatusCode,
			Code: "INVALID_RESPONSE", RequestID: requestID,
		}
	}
	return respBody, nil
}

func (c *httpClient) get(ctx context.Context, path string) ([]byte, error) {
	return c.request(ctx, "GET", path, nil)
}

func (c *httpClient) post(ctx context.Context, path string, body interface{}) ([]byte, error) {
	return c.request(ctx, "POST", path, body)
}

func (c *httpClient) setAPIKey(key string) {
	c.mu.Lock()
	c.apiKey = key
	flights := c.tokens.reset()
	c.mu.Unlock()
	cancelAll(flights)
}

func (c *httpClient) setBaseURL(url string) {
	c.mu.Lock()
	c.baseURL = url
	flights := c.tokens.reset()
	c.mu.Unlock()
	cancelAll(flights)
}

func (c *httpClient) snapshotConfig() (baseURL string, apiKey string) {
	c.mu.Lock()
	baseURL = c.baseURL
	apiKey = c.apiKey
	c.mu.Unlock()
	return
}

// parseAPIErrorData extracts all fields from an error response body.
func parseAPIErrorData(body []byte) map[string]interface{} {
	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil
	}
	return data
}

func parseAPIErrorMessage(status int, body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && payload.Error != "" {
		return payload.Error
	}
	if text := strings.TrimSpace(string(body)); text != "" {
		return text
	}
	return http.StatusText(status)
}
