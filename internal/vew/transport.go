package vew

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	clientResponseBodyLimit = 2 << 20
	maxServerRetryDelay     = time.Minute
)

// Config configures the VEW API and OAuth clients. ProjectAPIURL and
// PublishingAPIURL are optional and are used only by Projects and Publishing
// clients; APIURL continues to target Packaging.
type Config struct {
	APIURL, ProjectAPIURL, PublishingAPIURL, TokenURL, ClientID, ClientSecret string
	ProjectClientBootstrap                                                    bool
}

// Transport performs authenticated VEW HTTP requests.
type Transport struct {
	baseURL    *url.URL
	httpClient *http.Client
	// tokens authorizes every request, unless readTokens is set: then tokens
	// authorizes only the requests that may change VEW.
	tokens TokenSource
	// readTokens, when set, authorizes GET and HEAD requests with a token that
	// carries only the read scopes, so a client granted read scopes alone can
	// plan, refresh, and import.
	readTokens  TokenSource
	maxAttempts int
	sleep       func(context.Context, time.Duration) error
}

// NewTransport constructs an authenticated transport for the component API from
// validated HTTP(S) endpoints. Reads request component.read; writes request
// component.read and component.write.
func NewTransport(config Config) (*Transport, error) {
	return NewReadWriteTransport(config, []string{componentReadScope}, []string{componentWriteScope})
}

// NewTransportWithScopes constructs a transport whose token source requests the
// supplied scopes for every request instead of the default component scopes.
func NewTransportWithScopes(config Config, scopes ...string) (*Transport, error) {
	scope, err := joinScopes(scopes)
	if err != nil {
		return nil, err
	}
	return newTransport(config, scope)
}

// NewReadWriteTransport constructs a transport that chooses its token's scopes
// per request. GET and HEAD request only readScopes. Every other method
// requests readScopes and writeScopes together, the set a combined read and
// write transport has always requested, so clients granted both keep working.
// Each token is fetched on first use, so a client granted only readScopes can
// read without ever asking for the write scopes.
func NewReadWriteTransport(config Config, readScopes, writeScopes []string) (*Transport, error) {
	readScope, err := joinScopes(readScopes)
	if err != nil {
		return nil, err
	}
	if len(writeScopes) == 0 {
		return nil, errors.New("VEW OAuth write scopes must not be empty")
	}
	writeScope, err := joinScopes(append(append([]string{}, readScopes...), writeScopes...))
	if err != nil {
		return nil, err
	}
	transport, err := newTransport(config, writeScope)
	if err != nil {
		return nil, err
	}
	transport.readTokens, err = newOAuthTokenSource(config.TokenURL, config.ClientID, config.ClientSecret, readScope, transport.httpClient)
	if err != nil {
		return nil, err
	}
	return transport, nil
}

func joinScopes(scopes []string) (string, error) {
	if len(scopes) == 0 {
		return "", errors.New("VEW OAuth scopes must not be empty")
	}
	for _, scope := range scopes {
		if strings.TrimSpace(scope) == "" || strings.ContainsAny(scope, " \t\r\n") {
			return "", errors.New("VEW OAuth scope must be a nonempty token")
		}
	}
	return strings.Join(scopes, " "), nil
}

// tokenSource returns the token source that authorizes a request with method:
// the read-only one for GET and HEAD when the transport has one.
func (t *Transport) tokenSource(method string) TokenSource {
	if t.readTokens != nil && (method == http.MethodGet || method == http.MethodHead) {
		return t.readTokens
	}
	return t.tokens
}

func newTransport(config Config, scope string) (*Transport, error) {
	baseURL, err := parseHTTPURL(config.APIURL)
	if err != nil {
		return nil, errors.New("VEW API URL must be an absolute HTTPS URL or a loopback HTTP URL")
	}
	httpClient := secureHTTPClient(nil)
	tokens, err := newOAuthTokenSource(config.TokenURL, config.ClientID, config.ClientSecret, scope, httpClient)
	if err != nil {
		return nil, err
	}
	return &Transport{baseURL: baseURL, httpClient: httpClient, tokens: tokens, maxAttempts: 4, sleep: sleepContext}, nil
}

func parseHTTPURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname()))) {
		return nil, errors.New("invalid URL")
	}
	return u, nil
}

// ValidEndpointURL reports whether rawURL is an absolute HTTPS endpoint or an
// HTTP endpoint hosted on the local loopback interface for development use.
func ValidEndpointURL(rawURL string) bool {
	_, err := parseHTTPURL(rawURL)
	return err == nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func secureHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	clone := *client
	clone.CheckRedirect = sameOriginRedirect
	return &clone
}

func sameOriginRedirect(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	origin := via[0].URL
	if request.URL.Scheme != origin.Scheme || !strings.EqualFold(request.URL.Host, origin.Host) {
		return errors.New("redirect changed endpoint origin")
	}
	return nil
}

// Do sends a VEW request to a path made solely from separately escaped segments.
// It returns response headers so domain clients can inspect protocol metadata.
func (t *Transport) Do(ctx context.Context, method string, pathSegments []string, body []byte, idempotencyKey string) ([]byte, http.Header, error) {
	endpoint := t.url(pathSegments)
	tokens := t.tokenSource(method)
	forceRefresh, refreshed, transientAttempt := false, false, 0
	var lastErr error
	for {
		token, err := tokens.Token(ctx, forceRefresh)
		if err != nil {
			return nil, nil, errors.New("VEW API authentication failed")
		}
		forceRefresh = false
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, nil, errors.New("VEW API request could not be created")
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}
		resp, err := t.httpClient.Do(req)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			lastErr = errors.New("VEW API request failed")
			shouldRetry, retryErr := t.retry(ctx, transientAttempt, nil)
			if retryErr != nil {
				return nil, nil, retryErr
			}
			if !shouldRetry {
				return nil, nil, lastErr
			}
			transientAttempt++
			continue
		}
		responseBody, readErr := readResponseBody(resp.Body)
		if readErr != nil {
			lastErr = readErr
			if errors.Is(readErr, errResponseBodyTooLarge) {
				return nil, resp.Header, lastErr
			}
			shouldRetry, retryErr := t.retry(ctx, transientAttempt, nil)
			if retryErr != nil {
				return nil, resp.Header, retryErr
			}
			if !shouldRetry {
				return nil, resp.Header, lastErr
			}
			transientAttempt++
			continue
		}
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return responseBody, resp.Header, nil
		}
		apiErr := decodeAPIError(resp.StatusCode, responseBody, token)
		lastErr = apiErr
		if resp.StatusCode == http.StatusUnauthorized {
			if !refreshed {
				refreshed, forceRefresh = true, true
				continue
			}
			return nil, resp.Header, lastErr
		}
		shouldRetry, retryErr := t.retry(ctx, transientAttempt, &response{header: resp.Header, status: resp.StatusCode, apiErr: apiErr})
		if retryErr != nil {
			return nil, resp.Header, retryErr
		}
		if !shouldRetry {
			return nil, resp.Header, lastErr
		}
		transientAttempt++
	}
}

func (t *Transport) url(pathSegments []string) string {
	basePath, rawPath := strings.TrimSuffix(t.baseURL.Path, "/"), strings.TrimSuffix(t.baseURL.EscapedPath(), "/")
	for _, segment := range pathSegments {
		basePath += "/" + segment
		rawPath += "/" + escapePathSegment(segment)
	}
	u := *t.baseURL
	u.Path, u.RawPath = basePath, rawPath
	return u.String()
}
func escapePathSegment(value string) string {
	return strings.ReplaceAll(url.PathEscape(value), ".", "%2E")
}

type response struct {
	header http.Header
	status int
	apiErr *APIError
}

var errResponseBodyTooLarge = errors.New("VEW API response exceeds size limit")

func readResponseBody(body io.ReadCloser) ([]byte, error) {
	defer body.Close()
	content, err := io.ReadAll(io.LimitReader(body, clientResponseBodyLimit+1))
	if err != nil {
		return nil, errors.New("VEW API response could not be read")
	}
	if len(content) > clientResponseBodyLimit {
		return nil, errResponseBodyTooLarge
	}
	return content, nil
}
func decodeAPIError(status int, body []byte, authorizationValues ...string) *APIError {
	var problem Problem
	_ = json.Unmarshal(body, &problem)
	for _, value := range authorizationValues {
		if value == "" {
			continue
		}
		problem.Type = strings.ReplaceAll(problem.Type, value, "[redacted]")
		problem.Title = strings.ReplaceAll(problem.Title, value, "[redacted]")
		problem.Detail = strings.ReplaceAll(problem.Detail, value, "[redacted]")
		problem.Code = strings.ReplaceAll(problem.Code, value, "[redacted]")
		problem.RequestID = strings.ReplaceAll(problem.RequestID, value, "[redacted]")
	}
	return fmtAPIError(status, problem)
}
func (t *Transport) retry(ctx context.Context, attempt int, resp *response) (bool, error) {
	if attempt+1 >= t.maxAttempts || !retryable(resp) {
		return false, nil
	}
	if err := t.sleep(ctx, retryDelay(resp, attempt)); err != nil {
		return false, err
	}
	return true, nil
}
func retryable(resp *response) bool {
	if resp == nil {
		return true
	}
	if resp.status == http.StatusConflict {
		return resp.apiErr.Problem.Code == "IDEMPOTENCY_REQUEST_IN_PROGRESS"
	}
	return resp.status == http.StatusTooManyRequests || resp.status >= http.StatusInternalServerError || resp.apiErr.Problem.Retryable
}
func retryDelay(resp *response, attempt int) time.Duration {
	if resp != nil {
		if delay, ok := parseRetryAfter(resp.header.Get("Retry-After"), time.Now()); ok {
			return delay
		}
	}
	base := 250 * time.Millisecond
	if attempt == 1 {
		base = 500 * time.Millisecond
	} else if attempt >= 2 {
		base = time.Second
	}
	return base + time.Duration(rand.Float64()*0.25*float64(base))
}

// RetryAfter returns the server-provided delay from a Retry-After header.
// It accepts delta-seconds and HTTP dates, returning zero when no future delay
// was supplied. It is intentionally separate from retryDelay so asynchronous
// domain actions can hand the server's polling advice to a waiter.
func RetryAfter(header http.Header, now time.Time) time.Duration {
	delay, ok := parseRetryAfter(header.Get("Retry-After"), now)
	if !ok {
		return 0
	}
	return delay
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds >= 0 {
		const maxDurationSeconds = int64(1<<63-1) / int64(time.Second)
		if int64(seconds) > maxDurationSeconds {
			return 0, false
		}
		return capRetryDelay(time.Duration(seconds) * time.Second), true
	}
	if when, err := http.ParseTime(value); err == nil {
		delay := when.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return capRetryDelay(delay), true
	}
	return 0, false
}

func capRetryDelay(delay time.Duration) time.Duration {
	if delay > maxServerRetryDelay {
		return maxServerRetryDelay
	}
	return delay
}
func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
