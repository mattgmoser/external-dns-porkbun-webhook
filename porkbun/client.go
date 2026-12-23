// Package porkbun is a thin client for the Porkbun JSON DNS API.
//
// Auth: every request body must include {"apikey":..., "secretapikey":...}.
// All endpoints are POST. Responses always include {"status":"SUCCESS"|"ERROR", "message":"..."}.
//
// The client transparently retries on 5xx and transient network errors with
// exponential backoff. It serializes calls and spaces them more than a second
// apart. Porkbun documents a larger budget, 20 requests per 2 seconds for each
// key, but does not enforce it yet, and users of other clients still report
// throttling when calls follow each other closely. After a 429 the client sends
// nothing more until the time Porkbun asked for has passed, or five minutes if
// that is sooner.
package porkbun

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultBaseURL         = "https://api.porkbun.com/api/json/v3"
	defaultUserAgent       = "external-dns-porkbun-webhook"
	defaultRateMinGap      = 1100 * time.Millisecond
	defaultHTTPTimeout     = 10 * time.Second
	defaultMaxRetries      = 2
	maxServerRetryDelay    = 10 * time.Second
	maxCooldown            = 5 * time.Minute // longest pause after a 429, whatever Porkbun asks for
	maxErrorResponseBytes  = 64 << 10
	idempotencyKeyByteSize = 16
)

// Client is a Porkbun DNS API client.
type Client struct {
	apiKey       string
	secretAPIKey string
	baseURL      string
	userAgent    string
	httpClient   *http.Client

	// Rate limiting. coolUntil is set by a 429 and holds back every call.
	rateMu    sync.Mutex
	lastCall  time.Time
	coolUntil time.Time
	minGap    time.Duration

	// Retries
	maxRetries int
	maxBackoff time.Duration

	onWarnings func([]string)
	onRequest  func(operation, outcome string, err error)
}

// Outcomes passed to a request observer.
const (
	OutcomeSuccess     = "success"
	OutcomeRejected    = "rejected"     // Porkbun gave a final refusal
	OutcomeRateLimited = "rate_limited" // Porkbun asked the client to slow down
	OutcomeFailed      = "failed"       // no usable answer, or a server error
	OutcomeCanceled    = "canceled"     // the caller gave up first
)

// Option configures the client.
type Option func(*Client)

// WithBaseURL overrides the API base URL (useful for tests).
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

// WithHTTPClient overrides the HTTP client. Redirects are still rejected so a
// credential-bearing request body cannot be forwarded to another endpoint.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.httpClient = h } }

// WithUserAgent overrides the User-Agent header.
func WithUserAgent(ua string) Option { return func(c *Client) { c.userAgent = ua } }

// WithMinGap sets the minimum gap between requests (rate limiting).
func WithMinGap(d time.Duration) Option { return func(c *Client) { c.minGap = d } }

// WithMaxRetries sets the max number of retry attempts on transient errors.
func WithMaxRetries(n int) Option { return func(c *Client) { c.maxRetries = n } }

// WithRequestObserver is told about every request sent to Porkbun, retries
// included: the operation (ping, retrieve, create, edit or delete), one of the
// Outcome constants, and the error unless it succeeded.
func WithRequestObserver(f func(operation, outcome string, err error)) Option {
	return func(c *Client) { c.onRequest = f }
}

// WithWarningHandler receives the warnings Porkbun attaches to a successful
// response. The important one says that the domain is not delegated to Porkbun's
// nameservers, so that a write was stored but changes nothing that resolves.
func WithWarningHandler(f func(warnings []string)) Option {
	return func(c *Client) { c.onWarnings = f }
}

// New returns a Porkbun client. Pass options to override defaults.
func New(apiKey, secretAPIKey string, opts ...Option) *Client {
	c := &Client{
		apiKey:       apiKey,
		secretAPIKey: secretAPIKey,
		baseURL:      defaultBaseURL,
		userAgent:    defaultUserAgent,
		httpClient:   defaultHTTPClient(),
		minGap:       defaultRateMinGap,
		maxRetries:   defaultMaxRetries,
		maxBackoff:   8 * time.Second,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.httpClient == nil {
		c.httpClient = defaultHTTPClient()
	}
	// Clone rather than mutate a caller-provided client. Porkbun requests carry
	// credentials in their POST bodies, so following a 307/308 redirect could
	// disclose them to a different host.
	redirectSafeClient := *c.httpClient
	redirectSafeClient.CheckRedirect = rejectRedirect
	c.httpClient = &redirectSafeClient
	return c
}

// defaultHTTPClient speaks HTTP/1.1 only. When a connection dies silently, for
// example because a router restarted, HTTP/2 keeps sending every retry down the
// same dead connection until the kernel gives up on it about 15 minutes later
// (golang/go#36026). HTTP/1.1 drops a connection whose request timed out, so the
// next attempt opens a new one. Calls are serialized, so nothing is lost.
//
// Clone copies a TLS configuration that offers HTTP/2, and Protocols does not
// take the offer back. Porkbun would accept it and answer in a protocol that
// this client cannot read, so the configuration has to be reset.
func defaultHTTPClient() *http.Client {
	client := &http.Client{Timeout: defaultHTTPTimeout}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport := base.Clone() // keeps proxy settings and dial timeouts
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP1(true)
		transport.TLSClientConfig = nil
		client.Transport = transport
	}
	return client
}

// Record is a Porkbun DNS record.
type Record struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	TTL     string `json:"ttl"`
	Prio    string `json:"prio,omitempty"`
	Notes   string `json:"notes,omitempty"`
}

// TTLInt returns the TTL as an int (Porkbun returns strings).
func (r Record) TTLInt() int {
	v, _ := strconv.Atoi(r.TTL)
	return v
}

type baseRequest struct {
	APIKey       string `json:"apikey"`
	SecretAPIKey string `json:"secretapikey"`
}

type baseResponse struct {
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	Code      string `json:"code,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	// Warnings is documented as a list of strings. It stays raw here so that an
	// unexpected shape cannot turn a successful write into a decoding failure.
	Warnings json.RawMessage `json:"warnings,omitempty"`
}

func (r *baseResponse) responseBase() *baseResponse { return r }

// warningText returns the warnings, or the raw value if it is not a list.
func (r *baseResponse) warningText() []string {
	raw := rawJSONText(r.Warnings)
	if raw == "" {
		return nil
	}
	var warnings []string
	if json.Unmarshal(r.Warnings, &warnings) != nil {
		return []string{raw}
	}
	return warnings
}

type retrieveResponse struct {
	baseResponse
	Records recordList `json:"records"`
}

// recordList remembers whether the reply had a list at all. Without one it does
// not say that the zone is empty.
type recordList struct {
	records []Record
	found   bool
}

func (l *recordList) UnmarshalJSON(data []byte) error {
	l.found = true
	return json.Unmarshal(data, &l.records)
}

// Ping calls /ping to validate credentials. Useful at startup.
func (c *Client) Ping(ctx context.Context) error {
	var resp baseResponse
	if err := c.do(ctx, "/ping", baseRequest{c.apiKey, c.secretAPIKey}, &resp); err != nil {
		return err
	}
	return checkStatus(resp)
}

// Retrieve returns all DNS records for a domain.
func (c *Client) Retrieve(ctx context.Context, domain string) ([]Record, error) {
	var resp retrieveResponse
	if err := c.do(ctx, "/dns/retrieve/"+domain, baseRequest{c.apiKey, c.secretAPIKey}, &resp); err != nil {
		return nil, err
	}
	if err := checkStatus(resp.baseResponse); err != nil {
		return nil, err
	}
	return resp.Records.records, nil
}

func (r *retrieveResponse) complete() error {
	if !r.Records.found {
		return errors.New("the reply lists no records, not even an empty list")
	}
	return nil
}

// RecordInput is the body of a create/edit-record call.
type RecordInput struct {
	Name    string `json:"name,omitempty"` // subdomain (without root); empty = root
	Type    string `json:"type"`           // A, AAAA, CNAME, TXT, MX, etc.
	Content string `json:"content"`
	TTL     string `json:"ttl,omitempty"` // seconds; default 600 minimum
	Prio    string `json:"prio,omitempty"`
	Notes   string `json:"notes,omitempty"`
}

type recordRequest struct {
	baseRequest
	RecordInput
}

type createResponse struct {
	baseResponse
	ID json.Number `json:"id"`
}

// Create creates a DNS record. Returns the new record's ID.
func (c *Client) Create(ctx context.Context, domain string, in RecordInput) (string, error) {
	req := recordRequest{
		baseRequest: baseRequest{c.apiKey, c.secretAPIKey},
		RecordInput: in,
	}
	var resp createResponse
	if err := c.do(ctx, "/dns/create/"+domain, req, &resp); err != nil {
		return "", err
	}
	if err := checkStatus(resp.baseResponse); err != nil {
		return "", err
	}
	return resp.ID.String(), nil
}

func (r *createResponse) complete() error {
	if r.ID == "" {
		return errors.New("the reply does not name the new record")
	}
	return nil
}

// Edit replaces a record by ID.
func (c *Client) Edit(ctx context.Context, domain, id string, in RecordInput) error {
	req := recordRequest{
		baseRequest: baseRequest{c.apiKey, c.secretAPIKey},
		RecordInput: in,
	}
	var resp baseResponse
	if err := c.do(ctx, "/dns/edit/"+domain+"/"+id, req, &resp); err != nil {
		return err
	}
	return checkStatus(resp)
}

// Delete removes a record by ID.
func (c *Client) Delete(ctx context.Context, domain, id string) error {
	var resp baseResponse
	if err := c.do(ctx, "/dns/delete/"+domain+"/"+id, baseRequest{c.apiKey, c.secretAPIKey}, &resp); err != nil {
		return err
	}
	return checkStatus(resp)
}

// ----- internals -----

// APIError describes an error returned by the Porkbun API. HTTPStatus is zero
// when no HTTP response was available. RetryAfter is populated from a valid
// Retry-After or X-RateLimit-Reset response header.
type APIError struct {
	HTTPStatus int
	Code       string
	Message    string
	RequestID  string
	Retryable  bool
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e == nil {
		return "porkbun api error"
	}

	message := e.Message
	if message == "" {
		message = "(no message)"
	}

	details := make([]string, 0, 2)
	// Keep the long-standing error text for application errors returned with
	// HTTP 200 while still exposing the status through HTTPStatus.
	if e.HTTPStatus >= http.StatusBadRequest {
		details = append(details, fmt.Sprintf("http %d", e.HTTPStatus))
	}
	if e.Code != "" {
		details = append(details, "code "+e.Code)
	}

	prefix := "porkbun api error"
	if len(details) != 0 {
		prefix += " (" + strings.Join(details, ", ") + ")"
	}
	if e.RequestID != "" {
		return fmt.Sprintf("%s: %s (request id %s)", prefix, message, e.RequestID)
	}
	return prefix + ": " + message
}

// UncertainError wraps a failure after which the request may still take effect:
// Porkbun received it, or may have, and never gave a final answer. A create that
// timed out can still appear in the zone minutes later.
type UncertainError struct{ Err error }

func (e *UncertainError) Error() string { return e.Err.Error() }

// Unwrap exposes the underlying failure.
func (e *UncertainError) Unwrap() error { return e.Err }

func checkStatus(r baseResponse) error {
	if r.Status != "SUCCESS" {
		return apiErrorFromResponse(0, r, nil)
	}
	return nil
}

// do performs a request with retry, backoff, and rate limiting.
func (c *Client) do(ctx context.Context, path string, body any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	idempotencyKey, err := newIdempotencyKey()
	if err != nil {
		return fmt.Errorf("generating idempotency key: %w", err)
	}

	// Every attempt carries the same idempotency key, so a success settles the
	// request. After an attempt without a clear answer, a refusal does not: it may
	// be about the repetition alone, and the first attempt may still be under way.
	uncertain := false
	fail := func(err error) error {
		if uncertain {
			return &UncertainError{Err: err}
		}
		return err
	}
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			delay, retry := c.retryDelay(attempt, lastErr)
			if !retry {
				return fail(lastErr)
			}
			if err := waitContext(ctx, delay); err != nil {
				return fail(err)
			}
		}
		if err := c.waitRate(ctx); err != nil {
			return fail(err)
		}
		err := c.doOnce(ctx, path, body, out, idempotencyKey)
		c.observe(ctx, path, err)
		if err == nil {
			return nil
		}
		var apiErr *APIError
		switch {
		case !errors.As(err, &apiErr):
			uncertain = true // sent, but no usable reply
		case !apiErr.Retryable:
			return fail(err)
		case apiErr.HTTPStatus != http.StatusTooManyRequests:
			uncertain = true // failed part-way, or still running
		}
		if !isRetryable(err) {
			return fail(err)
		}
		c.coolDown(err)
		lastErr = err
	}
	return fail(fmt.Errorf("after %d retries: %w", c.maxRetries, lastErr))
}

func (c *Client) observe(ctx context.Context, path string, err error) {
	if c.onRequest == nil {
		return
	}
	operation, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(path, "/"), "dns/"), "/")
	outcome := OutcomeFailed
	var apiErr *APIError
	switch {
	case err == nil:
		outcome = OutcomeSuccess
	case errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusTooManyRequests:
		outcome = OutcomeRateLimited
	case apiErr != nil && !apiErr.Retryable:
		outcome = OutcomeRejected
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		// An attempt that times out by itself fails with the same error while the
		// caller is still waiting. That is Porkbun's failure.
		outcome = OutcomeCanceled
	}
	c.onRequest(operation, outcome, err)
}

// coolDown remembers how long Porkbun asked clients to stay away after a 429,
// for every later call and not only for the retry of this one. It deliberately
// ignores whatever goes beyond maxCooldown: a single bad header could otherwise
// stop DNS updates for a day, while asking too early costs one more 429.
func (c *Client) coolDown(err error) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusTooManyRequests || apiErr.RetryAfter <= 0 {
		return
	}
	until := time.Now().Add(min(apiErr.RetryAfter, maxCooldown))
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	if until.After(c.coolUntil) {
		c.coolUntil = until
	}
}

// waitRate blocks until at least minGap has passed since the previous call.
// If ctx is cancelled while waiting it returns ctx.Err without updating
// lastCall, so the next caller's pacing isn't shifted by an aborted wait.
func (c *Client) waitRate(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		c.rateMu.Lock()
		if err := ctx.Err(); err != nil {
			c.rateMu.Unlock()
			return err
		}
		now := time.Now()
		if pause := c.coolUntil.Sub(now); pause > maxServerRetryDelay {
			c.rateMu.Unlock()
			return &APIError{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "RATE_LIMIT_EXCEEDED",
				Message:    "not sent: still waiting out the rate limit Porkbun reported earlier",
				Retryable:  true,
				RetryAfter: pause,
			}
		}
		next := c.coolUntil
		if !c.lastCall.IsZero() && c.lastCall.Add(c.minGap).After(next) {
			next = c.lastCall.Add(c.minGap)
		}
		wait := next.Sub(now)
		if wait <= 0 {
			c.lastCall = now
			c.rateMu.Unlock()
			return nil
		}
		c.rateMu.Unlock()

		// Do not hold rateMu during the wait. Other callers can then observe
		// their own context cancellation; after waking, each caller rechecks
		// lastCall so only one can claim the next request slot.
		if err := waitContext(ctx, wait); err != nil {
			return err
		}
	}
}

func (c *Client) computeBackoff(attempt int) time.Duration {
	base := time.Duration(1<<attempt) * time.Second
	if base > c.maxBackoff {
		base = c.maxBackoff
	}
	// jitter ±25 %
	jitter := time.Duration(rand.Int63n(int64(base / 2)))
	return base + jitter - base/4
}

func (c *Client) retryDelay(attempt int, lastErr error) (time.Duration, bool) {
	delay := c.computeBackoff(attempt)
	var apiErr *APIError
	if !errors.As(lastErr, &apiErr) || apiErr.RetryAfter <= delay {
		return delay, true
	}
	// Waiting longer than this without a caller-supplied deadline could tie up
	// a webhook request indefinitely. Do not retry early when the server asks
	// for a longer pause; return the typed error to the caller instead.
	if apiErr.RetryAfter > maxServerRetryDelay {
		return 0, false
	}
	return apiErr.RetryAfter, true
}

func waitContext(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newIdempotencyKey() (string, error) {
	random := make([]byte, idempotencyKeyByteSize)
	if _, err := cryptorand.Read(random); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", random), nil
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *Client) doOnce(ctx context.Context, path string, body any, out any, idempotencyKey string) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encoding request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Idempotency-Key", idempotencyKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return &transientError{err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= http.StatusMultipleChoices {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBytes))
		return apiErrorFromHTTP(resp.StatusCode, resp.Header, responseBody)
	}
	responseTarget, commitResponse, err := freshResponseTarget(out)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(responseTarget); err != nil {
		return transientDecodeError(ctx, err)
	}
	// A second decode must reach a clean EOF. This catches a transport read
	// failure after the first JSON value and rejects unexpected trailing data.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return transientDecodeError(ctx, err)
	}
	if response, ok := responseTarget.(interface{ responseBase() *baseResponse }); ok {
		base := response.responseBase()
		switch base.Status {
		case "SUCCESS":
		case "ERROR":
			return apiErrorFromResponse(resp.StatusCode, *base, resp.Header)
		default:
			// This is no refusal: nothing says that a write did not take place.
			return transientDecodeError(ctx, fmt.Errorf("unknown status %q with message %q", base.Status, base.Message))
		}
		if warnings := base.warningText(); len(warnings) > 0 && c.onWarnings != nil {
			c.onWarnings(warnings)
		}
	}
	if response, ok := responseTarget.(interface{ complete() error }); ok {
		if err := response.complete(); err != nil {
			return transientDecodeError(ctx, err)
		}
	}
	commitResponse()
	return nil
}

func freshResponseTarget(out any) (any, func(), error) {
	value := reflect.ValueOf(out)
	if !value.IsValid() || value.Kind() != reflect.Pointer || value.IsNil() {
		return nil, nil, errors.New("response target must be a non-nil pointer")
	}
	fresh := reflect.New(value.Elem().Type())
	return fresh.Interface(), func() {
		value.Elem().Set(fresh.Elem())
	}, nil
}

func transientDecodeError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return &transientError{fmt.Errorf("decoding response: %w", err)}
}

func apiErrorFromHTTP(status int, header http.Header, body []byte) *APIError {
	type errorEnvelope struct {
		Message        string          `json:"message"`
		Code           json.RawMessage `json:"code"`
		RequestID      string          `json:"requestId"`
		RequestIDUpper string          `json:"requestID"`
		RequestIDSnake string          `json:"request_id"`
	}

	var envelope errorEnvelope
	structured := json.Unmarshal(body, &envelope) == nil
	message := envelope.Message
	if message == "" {
		if trimmed := strings.TrimSpace(string(body)); trimmed != "" && !structured {
			message = trimmed
		} else {
			message = http.StatusText(status)
		}
	}
	requestID := firstNonEmpty(envelope.RequestID, envelope.RequestIDUpper, envelope.RequestIDSnake, requestIDFromHeader(header))
	code := rawJSONText(envelope.Code)
	retryAfter, _ := retryAfterFromHeader(status, header, time.Now())
	return &APIError{
		HTTPStatus: status,
		Code:       code,
		Message:    message,
		RequestID:  requestID,
		Retryable:  retryableAPIError(status, code, message),
		RetryAfter: retryAfter,
	}
}

func apiErrorFromResponse(status int, response baseResponse, header http.Header) *APIError {
	retryAfter, _ := retryAfterFromHeader(status, header, time.Now())
	requestID := response.RequestID
	if requestID == "" {
		requestID = requestIDFromHeader(header)
	}
	return &APIError{
		HTTPStatus: status,
		Code:       response.Code,
		Message:    response.Message,
		RequestID:  requestID,
		Retryable:  retryableAPIError(status, response.Code, response.Message),
		RetryAfter: retryAfter,
	}
}

func retryableHTTPStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func retryableAPIError(status int, code, message string) bool {
	if strings.EqualFold(strings.TrimSpace(code), "IDEMPOTENCY_KEY_MISMATCH") {
		return false
	}
	if status == http.StatusConflict {
		return strings.EqualFold(strings.TrimSpace(code), "IDEMPOTENCY_KEY_IN_USE")
	}
	return retryableHTTPStatus(status) || retryablePorkbunError(code, message)
}

func retryablePorkbunError(code, message string) bool {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "RATE_LIMIT_EXCEEDED" || code == "TOO_MANY_REQUESTS" {
		return true
	}
	message = strings.ToLower(message)
	return strings.Contains(message, "rate limit") || strings.Contains(message, "too many requests")
}

func requestIDFromHeader(header http.Header) string {
	return firstNonEmpty(header.Get("X-Request-ID"), header.Get("Request-ID"))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func rawJSONText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	return strings.TrimSpace(string(raw))
}

// retryAfterFromHeader returns how long the server asked the client to wait.
// Porkbun sends X-RateLimit-Reset with every authenticated response, so outside
// a 429 it only describes the current window and is no reason to wait.
func retryAfterFromHeader(status int, header http.Header, now time.Time) (time.Duration, bool) {
	if value := strings.TrimSpace(header.Get("Retry-After")); value != "" {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
			return durationFromSeconds(seconds)
		}
		if retryAt, err := http.ParseTime(value); err == nil {
			if !retryAt.After(now) {
				return 0, true
			}
			return retryAt.Sub(now), true
		}
	}

	if value := strings.TrimSpace(header.Get("X-RateLimit-Reset")); value != "" && status == http.StatusTooManyRequests {
		reset, err := strconv.ParseInt(value, 10, 64)
		if err != nil || reset < 0 {
			return 0, false
		}
		// Porkbun sends the seconds left in the window. Also accept the common
		// convention of a Unix timestamp.
		if reset < 1_000_000_000 {
			return durationFromSeconds(reset)
		}
		if reset > 100_000_000_000 {
			reset /= 1000 // tolerate Unix milliseconds
		}
		resetAt := time.Unix(reset, 0)
		if !resetAt.After(now) {
			return 0, true
		}
		return resetAt.Sub(now), true
	}

	return 0, false
}

func durationFromSeconds(seconds int64) (time.Duration, bool) {
	const maxDurationSeconds = int64((1<<63 - 1) / int64(time.Second))
	if seconds > maxDurationSeconds {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

type transientError struct{ err error }

func (e *transientError) Error() string { return "transient: " + e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable
	}
	var te *transientError
	if errors.As(err, &te) {
		return true
	}
	// network-level errors
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}
