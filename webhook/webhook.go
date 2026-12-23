// Package webhook implements the HTTP API that external-dns expects from a
// webhook provider.
//
// The protocol (Content-Type: application/external.dns.webhook+json;version=1):
//
//	GET  /                  -> 200, DomainFilter JSON     (negotiate)
//	GET  /records           -> 200, [Endpoint, ...]       (current state)
//	POST /records           -> 204                         (apply changes)
//	POST /adjustendpoints   -> 200, [Endpoint, ...]       (canonicalise)
//	GET  /healthz           -> 200 if alive
//	GET  /readyz            -> 200 if cred-checked + DNS reachable
//	GET  /metrics           -> Prometheus
//
// The DomainFilter response shape comes from endpoint.DomainFilter's own
// MarshalJSON (currently {"include":[...],"exclude":[...]}); we don't dictate
// it here, we just emit whatever the type produces.
package webhook

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
	providerimpl "github.com/mattgmoser/external-dns-porkbun-webhook/provider"
)

// MediaType is the content type external-dns expects.
const MediaType = "application/external.dns.webhook+json;version=1"

const (
	// maxChangesBytes bounds an ApplyChanges request. ExternalDNS sends every
	// name it wants, however few records the zone has room for, so one Ingress
	// with thousands of hosts makes a large one. 8 MiB hold about 22,000 new
	// hosts and took 75 MiB of the 96 MiB the chart allows the container. 12 MiB
	// got it killed.
	maxChangesBytes = 8 << 20
	// maxEndpointsBytes bounds an AdjustEndpoints request, which lists every
	// endpoint in the cluster whatever its zone, and the answer to it. It is the
	// longest answer that ExternalDNS accepts by default.
	maxEndpointsBytes = 32 << 20
	// maxOwnEndpointsBytes bounds the part of it that is kept, the endpoints in
	// the provider's scope. 4 MiB hold more than ten times as many hosts as a
	// Porkbun zone has room for, which is 2,500 records.
	maxOwnEndpointsBytes = 4 << 20

	// shutdownTimeout bounds the whole shutdown. It covers the 20 seconds a
	// provider may need to finish a DNS name. Kubernetes kills the container 30
	// seconds after asking it to stop, unless the Pod says otherwise.
	shutdownTimeout = 25 * time.Second
)

// Provider is the contract this webhook serves. The provider package's *Provider
// implements it.
type Provider interface {
	Records(ctx context.Context) ([]*endpoint.Endpoint, error)
	// ApplyChanges starts no further DNS name once ctx has ended. It still
	// finishes the one it is working on, within about 20 seconds.
	ApplyChanges(ctx context.Context, changes *plan.Changes) error
	AdjustEndpoints([]*endpoint.Endpoint) ([]*endpoint.Endpoint, error)
	GetDomainFilter() *endpoint.DomainFilter
	// Manages reports whether a DNS name is in the provider's scope. It must
	// accept every name that GetDomainFilter matches, in any spelling. The server
	// leaves the others out of AdjustEndpoints, and for a name that only the
	// filter matches, ExternalDNS would then plan to delete the live record.
	Manages(name string) bool
	// OnHold counts the DNS names that the provider refuses to change right now,
	// together with others.
	OnHold(others ...providerimpl.HeldName) int
	// Ready returns nil when the zone can be read, and an error matching
	// provider.ErrBusy when a write in progress prevents the check.
	Ready(ctx context.Context) error
}

// Config is the webhook server config.
type Config struct {
	Provider     Provider
	Addr         string // "127.0.0.1:8888" (safe sidecar default)
	OpsAddr      string // ":8080" (healthz, readyz, metrics)
	ReadTimeout  time.Duration
	WriteTimeout time.Duration // zero disables the deadline; request cancellation still propagates
	IdleTimeout  time.Duration
	// ApplyTimeout ends a write batch that runs long. It must be shorter than
	// ExternalDNS's own deadline: ExternalDNS exits when that expires, but
	// retries after the 504 it gets here. Zero means no limit.
	ApplyTimeout  time.Duration
	Metrics       *Metrics // optional; created internally if nil
	OnReadyChange func(bool)
}

// Server runs the two HTTP servers (webhook + ops). Use New to construct.
type Server struct {
	cfg       Config
	apiServer *http.Server
	opsServer *http.Server
	ready     atomic.Bool
	applied   atomic.Bool // changes arrived since the last successful AdjustEndpoints
	wg        sync.WaitGroup
	metrics   *Metrics

	requests       context.Context // parent of every webhook request
	cancelRequests context.CancelFunc
}

// New constructs a server.
func New(cfg Config) *Server {
	if cfg.Provider == nil {
		panic("provider required")
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:8888"
	}
	if cfg.OpsAddr == "" {
		cfg.OpsAddr = ":8080"
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 90 * time.Second
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics()
	}
	s := &Server{cfg: cfg, metrics: cfg.Metrics}
	s.requests, s.cancelRequests = context.WithCancel(context.Background())

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/", s.withMetrics("root", s.handleRoot))
	apiMux.HandleFunc("/records", s.withMetrics("records", s.handleRecords))
	apiMux.HandleFunc("/adjustendpoints", s.withMetrics("adjustendpoints", s.handleAdjust))
	s.apiServer = &http.Server{
		Addr:              cfg.Addr,
		Handler:           apiMux,
		BaseContext:       func(net.Listener) context.Context { return s.requests },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
	}

	opsMux := http.NewServeMux()
	opsMux.HandleFunc("/healthz", s.handleHealthz)
	opsMux.HandleFunc("/readyz", s.handleReadyz)
	opsMux.Handle("/metrics", s.metrics.Handler())
	opsMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		fmt.Fprintln(w, "external-dns-porkbun-webhook")
		fmt.Fprintln(w, "  /healthz   - liveness")
		fmt.Fprintln(w, "  /readyz    - readiness (creds + reachability)")
		fmt.Fprintln(w, "  /metrics   - Prometheus")
	})
	s.opsServer = &http.Server{
		Addr:              cfg.OpsAddr,
		Handler:           opsMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		// Unlike the loopback listener, any Pod can reach this one. Small limits
		// keep unfinished requests from using up the container's memory.
		MaxHeaderBytes: 4 << 10,
	}
	return s
}

// Run starts both servers and blocks until ctx is cancelled. Performs an
// initial readiness check against the configured zone before flipping ready=true.
func (s *Server) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	s.wg.Add(3)
	errCh := make(chan error, 2)

	go func() {
		defer s.wg.Done()
		log.WithField("addr", s.apiServer.Addr).Info("webhook listening")
		if err := s.apiServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("webhook server: %w", err)
		}
	}()
	go func() {
		defer s.wg.Done()
		log.WithField("addr", s.opsServer.Addr).Info("ops listening")
		if err := s.opsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("ops server: %w", err)
		}
	}()

	go func() {
		defer s.wg.Done()
		s.checkReadiness(runCtx)
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		runErr = err
	}
	cancel()
	return errors.Join(runErr, s.shutdown())
}

func (s *Server) checkReadiness(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	check := s.readinessCheck(ctx)
	check() // initial
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}

// readinessCheck returns a function that runs one readiness check and reports
// the first result and every change after it.
func (s *Server) readinessCheck(ctx context.Context) func() {
	first := true
	return func() {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := s.cfg.Provider.Ready(ctx)
		if errors.Is(err, providerimpl.ErrBusy) {
			// Keep the last known state until a check can actually run.
			return
		}
		now := err == nil
		old := s.ready.Swap(now)
		if first || old != now {
			if now {
				log.WithField("ready", now).Info("readiness changed")
			} else {
				log.WithField("ready", now).WithError(err).Warn("readiness changed")
			}
			if s.cfg.OnReadyChange != nil {
				s.cfg.OnReadyChange(now)
			}
		}
		s.metrics.SetReady(now)
		first = false
	}
}

// shutdown cancels the requests in progress, stops accepting new ones and waits
// for the handlers. A running write needs no time of its own before that: the
// provider still finishes the DNS name it is working on.
func (s *Server) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	s.cancelRequests()

	opsErr := make(chan error, 1)
	go func() { opsErr <- s.opsServer.Shutdown(ctx) }()
	err := errors.Join(s.apiServer.Shutdown(ctx), <-opsErr)
	s.wg.Wait()
	return err
}

// ----- handlers -----

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	// "/" is a catch-all in net/http; reject anything that isn't actually root.
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	df := s.cfg.Provider.GetDomainFilter()
	w.Header().Set("Content-Type", MediaType)
	w.Header().Set("Vary", "Accept")
	if err := json.NewEncoder(w).Encode(df); err != nil {
		log.WithError(err).Warn("encode domain filter")
	}
}

func (s *Server) handleRecords(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.getRecords(w, r)
	case http.MethodPost:
		s.applyChanges(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) getRecords(w http.ResponseWriter, r *http.Request) {
	eps, err := s.cfg.Provider.Records(r.Context())
	if err != nil {
		log.WithError(err).Error("Records failed")
		writeProviderError(w, err)
		return
	}
	s.metrics.ObserveEndpoints(len(eps))
	w.Header().Set("Content-Type", MediaType)
	if err := json.NewEncoder(w).Encode(eps); err != nil {
		log.WithError(err).Warn("encode records")
	}
}

func (s *Server) applyChanges(w http.ResponseWriter, r *http.Request) {
	s.applied.Store(true) // even if the request is refused: there was something to change
	if !hasWebhookContentType(r) {
		s.metrics.applyErrors.Add(1)
		http.Error(w, "expected webhook media type", http.StatusUnsupportedMediaType)
		return
	}
	// ExternalDNS's deadline runs from the start of the request, so reading it
	// counts as well.
	ctx := r.Context()
	if s.cfg.ApplyTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.ApplyTimeout)
		defer cancel()
	}
	changes, err := decodeChanges(http.MaxBytesReader(w, r.Body, maxChangesBytes))
	if err != nil {
		s.metrics.applyErrors.Add(1)
		writeDecodeError(w, err)
		return
	}
	s.metrics.ObserveChanges(len(changes.Create), len(changes.UpdateNew), len(changes.Delete))
	err = s.cfg.Provider.ApplyChanges(ctx, changes)
	var heldErr *providerimpl.HeldError
	if errors.As(err, &heldErr) {
		s.metrics.SetHeldNames(s.cfg.Provider.OnHold(heldErr.Names...))
	} else if err == nil {
		s.metrics.SetHeldNames(s.cfg.Provider.OnHold())
	}
	if err != nil {
		log.WithError(err).Error("ApplyChanges failed")
		s.metrics.applyErrors.Add(1)
		writeProviderError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdjust(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !hasWebhookContentType(r) {
		http.Error(w, "expected webhook media type", http.StatusUnsupportedMediaType)
		return
	}
	eps, err := decodeEndpoints(http.MaxBytesReader(w, r.Body, maxEndpointsBytes), s.cfg.Provider.Manages)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	out, err := s.cfg.Provider.AdjustEndpoints(eps)
	var size byteCounter
	if err == nil {
		err = encodeEndpoints(&size, out)
	}
	if err != nil {
		log.WithError(err).Error("AdjustEndpoints failed")
		writeProviderError(w, err)
		return
	}
	// Adjusting makes endpoints longer, and ExternalDNS exits when an answer is
	// longer than it accepts. It retries after this status.
	if size > maxEndpointsBytes {
		log.WithFields(log.Fields{"bytes": size, "limit": maxEndpointsBytes}).
			Error("the adjusted endpoints are more than ExternalDNS accepts; no DNS name can change until the cluster has fewer")
		http.Error(w, "response body too large", http.StatusInsufficientStorage)
		return
	}
	// ExternalDNS calls this once per reconciliation, and calls ApplyChanges
	// afterwards only if there is something to change. So if the previous one
	// ended without ApplyChanges, no batch holds a name any more, for example
	// because the offending Ingress was deleted. A failure above ends a
	// reconciliation too, and says nothing about names.
	if !s.applied.Swap(false) {
		s.metrics.SetHeldNames(s.cfg.Provider.OnHold())
	}
	w.Header().Set("Content-Type", MediaType)
	w.Header().Set("Content-Length", strconv.FormatInt(int64(size), 10))
	if err := encodeEndpoints(w, out); err != nil {
		log.WithError(err).Warn("encode adjustendpoints")
	}
}

func hasWebhookContentType(r *http.Request) bool {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/external.dns.webhook+json" && params["version"] == "1"
}

// decodeChanges reads a plan.Changes one endpoint at a time. Decoding it as a
// whole would first hold all of its text in memory as well.
func decodeChanges(body io.Reader) (*plan.Changes, error) {
	dec := json.NewDecoder(body)
	start, err := dec.Token()
	if err != nil {
		return nil, err
	}
	changes := &plan.Changes{}
	if start == nil { // null, no changes in Go
		return changes, expectEnd(dec)
	}
	if start != json.Delim('{') {
		return nil, fmt.Errorf("expected an object with lists of changes, got %v", start)
	}
	// The keys of plan.Changes, in lower case because encoding/json ignores case.
	lists := map[string]*[]*endpoint.Endpoint{
		"create":    &changes.Create,
		"updateold": &changes.UpdateOld,
		"updatenew": &changes.UpdateNew,
		"delete":    &changes.Delete,
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(fmt.Sprint(token)) // always a string here
		list, known := lists[key]
		switch {
		case !known:
			err = dec.Decode(new(json.RawMessage)) // skip it, as encoding/json does
		case list == nil:
			err = fmt.Errorf("%q appears twice", token)
		default:
			err = decodeList(dec, func(ep *endpoint.Endpoint) { *list = append(*list, ep) })
			lists[key] = nil
		}
		if err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, err
	}
	return changes, expectEnd(dec)
}

// decodeEndpoints leaves out the endpoints outside the provider's scope.
// ExternalDNS sends those of every zone, because it applies domain filters
// afterwards. A single Ingress can list tens of thousands of names, and keeping
// them all would let anyone who can create one push this container over its
// memory limit. ExternalDNS does not need them back: its planner drops every
// name that the provider's domain filter does not match. Only its report on
// DNSEndpoint objects still counts them, which in v0.24.0 is a debug message.
func decodeEndpoints(body io.Reader, manages func(string) bool) ([]*endpoint.Endpoint, error) {
	dec := json.NewDecoder(body)
	var eps []*endpoint.Endpoint
	var read, own int64
	err := decodeList(dec, func(ep *endpoint.Endpoint) {
		size := dec.InputOffset() - read
		read += size
		if ep != nil && !manages(ep.DNSName) {
			return
		}
		if own += size; own <= maxOwnEndpointsBytes {
			eps = append(eps, ep)
		}
	})
	if err != nil {
		return nil, err
	}
	if own > maxOwnEndpointsBytes {
		// Leaving some out would make ExternalDNS delete their records.
		return nil, fmt.Errorf("%d bytes of endpoints in this zone: %w", own, &http.MaxBytesError{Limit: maxOwnEndpointsBytes})
	}
	return eps, expectEnd(dec)
}

// decodeList passes on the endpoints of a list as it reads them.
func decodeList(dec *json.Decoder, add func(*endpoint.Endpoint)) error {
	start, err := dec.Token()
	if err != nil {
		return err
	}
	if start == nil { // null, an empty list in Go
		return nil
	}
	if start != json.Delim('[') {
		return fmt.Errorf("expected a list of endpoints, got %v", start)
	}
	for dec.More() {
		var ep *endpoint.Endpoint
		if err := dec.Decode(&ep); err != nil {
			return err
		}
		add(ep)
	}
	_, err = dec.Token() // the closing bracket
	return err
}

// encodeEndpoints writes the list without building all of it in memory first.
func encodeEndpoints(w io.Writer, eps []*endpoint.Endpoint) error {
	buf := bufio.NewWriter(w)
	enc := json.NewEncoder(buf)
	separator := byte('[')
	for _, ep := range eps {
		if err := buf.WriteByte(separator); err != nil {
			return err
		}
		if err := enc.Encode(ep); err != nil {
			return err
		}
		separator = ','
	}
	end := "]\n"
	if len(eps) == 0 {
		end = "[]\n"
	}
	if _, err := buf.WriteString(end); err != nil {
		return err
	}
	return buf.Flush()
}

// byteCounter counts what is written to it.
type byteCounter int64

func (c *byteCounter) Write(p []byte) (int, error) {
	*c += byteCounter(len(p))
	return len(p), nil
}

func expectEnd(dec *json.Decoder) error {
	_, err := dec.Token()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("body must contain one JSON value")
	}
	return fmt.Errorf("trailing data: %w", err)
}

// writeDecodeError answers a request that could not be read. A malformed one is
// a protocol error, and 400 makes ExternalDNS stop. One that is too large
// depends on what the cluster contains right now, so it gets a status that
// ExternalDNS retries. So does one that did not arrive in time: it is decoded
// while it arrives, and a busy node can be slow at that.
func writeDecodeError(w http.ResponseWriter, err error) {
	// ExternalDNS logs only the status code of a refused request.
	log.WithError(err).Error("cannot read the request from ExternalDNS")
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "request body too large", http.StatusInsufficientStorage)
		return
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		http.Error(w, "request body not received", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
}

func writeProviderError(w http.ResponseWriter, err error) {
	status := providerErrorStatus(err)
	message := http.StatusText(status)
	// Validation failures describe only the request ExternalDNS supplied and
	// are useful to operators. Backend errors stay in logs so a legacy exposed
	// deployment does not disclose Porkbun response details to arbitrary Pods.
	var heldErr *providerimpl.HeldError
	var validationErr *providerimpl.ValidationError
	switch {
	case errors.As(err, &heldErr):
		message = fmt.Sprintf("%d name(s) not applied; the webhook log has the reasons", len(heldErr.Names))
	case errors.As(err, &validationErr):
		message = validationErr.Error()
	}
	http.Error(w, message, status)
}

// providerErrorStatus picks the status for a provider error. ExternalDNS retries
// after 500 to 510 and exits on anything else, so a 4xx is only right for a
// request that can never succeed however often it is repeated.
func providerErrorStatus(err error) int {
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}

	var apiErr *porkbun.APIError
	fromAPI := errors.As(err, &apiErr)
	if fromAPI && (apiErr.Retryable || apiErr.HTTPStatus == http.StatusTooManyRequests || apiErr.HTTPStatus >= http.StatusInternalServerError) {
		return http.StatusServiceUnavailable
	}

	// Some names were held and the rest were applied. This has to come before
	// the validation check: an invalid endpoint is one reason to hold a name,
	// and answering 400 for it would stop DNS sync for every other name.
	var heldErr *providerimpl.HeldError
	if errors.As(err, &heldErr) {
		return http.StatusInternalServerError
	}
	var validationErr *providerimpl.ValidationError
	if errors.As(err, &validationErr) {
		return http.StatusBadRequest
	}
	if fromAPI {
		// A permanent Porkbun rejection is a failure of the webhook's upstream,
		// not of ExternalDNS's authentication to this sidecar.
		return http.StatusBadGateway
	}

	var networkErr net.Error
	if errors.As(err, &networkErr) || errors.Is(err, context.Canceled) {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	fmt.Fprintln(w, "ok")
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.ready.Load() {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ready")
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprintln(w, "not ready (credentials / reachability)")
}

// withMetrics wraps a handler to record per-route metrics.
func (s *Server) withMetrics(route string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, code: 200}
		h(rw, r)
		s.metrics.ObserveRequest(route, r.Method, rw.code, time.Since(start))
	}
}

type statusWriter struct {
	http.ResponseWriter
	code        int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}
