package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
	providerimpl "github.com/mattgmoser/external-dns-porkbun-webhook/provider"
)

type fakeProvider struct {
	mu         sync.Mutex
	records    []*endpoint.Endpoint
	recordsErr error
	changes    *plan.Changes
	applying   chan struct{} // if set, ApplyChanges reports here and then runs until its context ends
	finishing  chan struct{} // if set, it then goes on until the test receives from here
	applyErr   error
	adjusted   []*endpoint.Endpoint // if set, the answer of AdjustEndpoints
	adjustErr  error
	onHold     int
	ctxErr     error // of the latest ApplyChanges when it began
	filter     *endpoint.DomainFilter
}

func (p *fakeProvider) Records(context.Context) ([]*endpoint.Endpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.records, p.recordsErr
}

func (p *fakeProvider) Manages(name string) bool { return strings.HasSuffix(name, "example.com") }

func (p *fakeProvider) Ready(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.recordsErr
}

func (p *fakeProvider) ApplyChanges(ctx context.Context, changes *plan.Changes) error {
	p.ctxErr = ctx.Err()
	if p.applying != nil {
		p.applying <- struct{}{}
		<-ctx.Done()
		if p.finishing != nil {
			p.finishing <- struct{}{}
		}
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.changes = changes
	return p.applyErr
}

func (p *fakeProvider) OnHold(others ...providerimpl.HeldName) int { return p.onHold + len(others) }

func (p *fakeProvider) AdjustEndpoints(eps []*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	if p.adjustErr != nil {
		return nil, p.adjustErr
	}
	if p.adjusted != nil {
		return p.adjusted, nil
	}
	for _, ep := range eps {
		if ep != nil && ep.RecordTTL > 0 && ep.RecordTTL < 600 {
			ep.RecordTTL = 600
		}
	}
	return eps, nil
}

func TestProviderErrorsUseMeaningfulHTTPStatus(t *testing.T) {
	invalidName := &providerimpl.HeldError{Names: []providerimpl.HeldName{{
		Name: "x.example.com", Err: &providerimpl.ValidationError{Err: errors.New("bad target")},
	}}}
	rejectedName := &providerimpl.HeldError{Names: []providerimpl.HeldName{{
		Name: "x.example.com", Err: &porkbun.APIError{HTTPStatus: http.StatusBadRequest, Message: "backend detail"},
	}}}
	tests := []struct {
		name string
		err  error
		want int
		hide string
	}{
		{name: "invalid change set", err: &providerimpl.ValidationError{Err: errors.New("outside zone")}, want: http.StatusBadRequest},
		{name: "deadline", err: context.DeadlineExceeded, want: http.StatusGatewayTimeout},
		{name: "Porkbun rate limit", err: &porkbun.APIError{HTTPStatus: http.StatusTooManyRequests, Message: "backend detail", Retryable: true}, want: http.StatusServiceUnavailable, hide: "backend detail"},
		{name: "Porkbun permanent rejection", err: &porkbun.APIError{HTTPStatus: http.StatusForbidden}, want: http.StatusBadGateway},
		{name: "internal error", err: errors.New("unexpected"), want: http.StatusInternalServerError},
		{name: "name held for an invalid endpoint", err: invalidName, want: http.StatusInternalServerError},
		{name: "name rejected by Porkbun", err: rejectedName, want: http.StatusInternalServerError, hide: "backend detail"},
		{name: "deadline after a held name", err: errors.Join(context.DeadlineExceeded, invalidName), want: http.StatusGatewayTimeout},
		{name: "rate limit after a held name", err: errors.Join(&porkbun.APIError{HTTPStatus: http.StatusTooManyRequests, Retryable: true}, invalidName), want: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakeProvider{applyErr: tt.err}
			s := newHandlerServer(p)
			rr := serveAPI(s, http.MethodPost, "/records", MediaType, []byte(`{}`))
			if rr.Code != tt.want {
				t.Fatalf("status=%d, want=%d body=%s", rr.Code, tt.want, rr.Body.String())
			}
			if tt.hide != "" && strings.Contains(rr.Body.String(), tt.hide) {
				t.Fatalf("response body disclosed backend detail: %s", rr.Body.String())
			}
		})
	}
}

func (p *fakeProvider) GetDomainFilter() *endpoint.DomainFilter { return p.filter }

func newHandlerServer(p *fakeProvider) *Server {
	if p.filter == nil {
		p.filter = endpoint.NewDomainFilter([]string{"example.com"})
	}
	return New(Config{Provider: p})
}

func serveAPI(s *Server, method, path, contentType string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rr := httptest.NewRecorder()
	s.apiServer.Handler.ServeHTTP(rr, req)
	return rr
}

func serveOps(s *Server, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rr := httptest.NewRecorder()
	s.opsServer.Handler.ServeHTTP(rr, req)
	return rr
}

func TestWebhookProtocolHandlers(t *testing.T) {
	p := &fakeProvider{records: []*endpoint.Endpoint{{
		DNSName: "app.example.com", RecordType: "A", Targets: endpoint.Targets{"192.0.2.1"}, RecordTTL: 600,
	}}}
	s := newHandlerServer(p)

	t.Run("negotiate", func(t *testing.T) {
		rr := serveAPI(s, http.MethodGet, "/", "", nil)
		if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != MediaType {
			t.Fatalf("status=%d content-type=%q body=%s", rr.Code, rr.Header().Get("Content-Type"), rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "example.com") {
			t.Fatalf("domain filter missing from %s", rr.Body.String())
		}
	})

	t.Run("records", func(t *testing.T) {
		rr := serveAPI(s, http.MethodGet, "/records", "", nil)
		if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != MediaType {
			t.Fatalf("status=%d content-type=%q body=%s", rr.Code, rr.Header().Get("Content-Type"), rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "app.example.com") {
			t.Fatalf("endpoint missing from %s", rr.Body.String())
		}
	})

	t.Run("apply", func(t *testing.T) {
		body := []byte(`{"create":[{"dnsName":"new.example.com","targets":["192.0.2.2"],"recordType":"A","recordTTL":600}]}`)
		rr := serveAPI(s, http.MethodPost, "/records", MediaType, body)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.changes == nil || len(p.changes.Create) != 1 || p.changes.Create[0].DNSName != "new.example.com" {
			t.Fatalf("changes = %#v", p.changes)
		}
	})

	t.Run("adjust", func(t *testing.T) {
		body := []byte(`[{"dnsName":"new.example.com","targets":["192.0.2.2"],"recordType":"A","recordTTL":60}]`)
		rr := serveAPI(s, http.MethodPost, "/adjustendpoints", MediaType, body)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"recordTTL":600`) {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(rr.Body.Len()) {
			t.Fatalf("Content-Length = %q for %d bytes", got, rr.Body.Len())
		}
	})
}

func TestWebhookRejectsInvalidRequests(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})

	tests := []struct {
		name        string
		method      string
		path        string
		contentType string
		body        []byte
		want        int
	}{
		{name: "unknown path", method: http.MethodGet, path: "/nope", want: http.StatusNotFound},
		{name: "root method", method: http.MethodPost, path: "/", want: http.StatusMethodNotAllowed},
		{name: "records method", method: http.MethodPut, path: "/records", want: http.StatusMethodNotAllowed},
		{name: "missing media type", method: http.MethodPost, path: "/records", body: []byte(`{}`), want: http.StatusUnsupportedMediaType},
		{name: "wrong version", method: http.MethodPost, path: "/records", contentType: "application/external.dns.webhook+json;version=2", body: []byte(`{}`), want: http.StatusUnsupportedMediaType},
		{name: "malformed json", method: http.MethodPost, path: "/records", contentType: MediaType, body: []byte(`{`), want: http.StatusBadRequest},
		{name: "trailing json", method: http.MethodPost, path: "/records", contentType: MediaType, body: []byte(`{} {}`), want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := serveAPI(s, tt.method, tt.path, tt.contentType, tt.body)
			if rr.Code != tt.want {
				t.Fatalf("status=%d, want=%d body=%s", rr.Code, tt.want, rr.Body.String())
			}
		})
	}
}

// How much ExternalDNS sends depends on the cluster, so a request that is too
// large gets a status ExternalDNS retries instead of one that makes it exit.
func TestRequestBodyLimits(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	for path, limit := range map[string]int{"/records": maxChangesBytes, "/adjustendpoints": maxEndpointsBytes} {
		body := []byte(`[{"padding":"` + strings.Repeat("x", limit) + `"}]`)
		if path == "/records" {
			body = body[1 : len(body)-1]
		}
		rr := serveAPI(s, http.MethodPost, path, MediaType, body)
		if rr.Code < 500 || rr.Code > 510 {
			t.Errorf("%s: status=%d body=%s, want one ExternalDNS retries", path, rr.Code, rr.Body.String())
		}
	}
}

// A request is decoded while it arrives. On a busy node that can outlast the
// read timeout, which is no reason for ExternalDNS to exit.
func TestRequestThatDoesNotArriveInTimeIsRetried(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	for _, path := range []string{"/records", "/adjustendpoints"} {
		req := httptest.NewRequest(http.MethodPost, path, iotest.ErrReader(os.ErrDeadlineExceeded))
		req.Header.Set("Content-Type", MediaType)
		rr := httptest.NewRecorder()
		s.apiServer.Handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status = %d, want %d", path, rr.Code, http.StatusServiceUnavailable)
		}
	}
}

func TestAdjustEndpointsRequestForms(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	for body, want := range map[string]int{
		`[]`:       http.StatusOK,
		`null`:     http.StatusOK,
		` [ ] `:    http.StatusOK,
		`[null]`:   http.StatusOK,
		``:         http.StatusBadRequest,
		`[`:        http.StatusBadRequest,
		`{}`:       http.StatusBadRequest,
		`[] []`:    http.StatusBadRequest,
		`[{}`:      http.StatusBadRequest,
		`["name"]`: http.StatusBadRequest,
	} {
		rr := serveAPI(s, http.MethodPost, "/adjustendpoints", MediaType, []byte(body))
		if rr.Code != want {
			t.Errorf("%q: status=%d body=%s, want %d", body, rr.Code, rr.Body.String(), want)
			continue
		}
		var eps []*endpoint.Endpoint
		if want == http.StatusOK {
			if err := json.Unmarshal(rr.Body.Bytes(), &eps); err != nil || eps == nil {
				t.Errorf("%q: response %q is not a list: %v", body, rr.Body.String(), err)
			}
		}
	}
}

func TestApplyChangesRequestForms(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	for body, want := range map[string]int{
		`null`:                        http.StatusNoContent,
		` { } `:                       http.StatusNoContent,
		`{"create":null,"delete":[]}`: http.StatusNoContent,
		`{"unknown":{"create":[1]}}`:  http.StatusNoContent,
		``:                            http.StatusBadRequest,
		`[]`:                          http.StatusBadRequest,
		`{"create":{}}`:               http.StatusBadRequest,
		`{"create":["name"]}`:         http.StatusBadRequest,
		`{"create":[{}]`:              http.StatusBadRequest,
		`{"create":[{}}`:              http.StatusBadRequest,
		`{"unknown":[}`:               http.StatusBadRequest,
		`{"create":[{}],"create":[]}`: http.StatusBadRequest,
		`{"create":[{}],"Create":[]}`: http.StatusBadRequest,
		`{"create":[]} {"create":[]}`: http.StatusBadRequest,
	} {
		rr := serveAPI(s, http.MethodPost, "/records", MediaType, []byte(body))
		if rr.Code != want {
			t.Errorf("%q: status=%d body=%s, want %d", body, rr.Code, rr.Body.String(), want)
		}
	}
}

// decodeChanges spells out the lists of plan.Changes. One that an ExternalDNS
// update adds would be skipped as unknown and still be reported as applied.
func TestEveryListOfChangesReachesTheProvider(t *testing.T) {
	var sent plan.Changes
	lists := reflect.ValueOf(&sent).Elem()
	for i := range lists.NumField() {
		name := lists.Type().Field(i).Name + ".example.com"
		lists.Field(i).Set(reflect.ValueOf([]*endpoint.Endpoint{{DNSName: name}}))
	}
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{}
	serveAPI(newHandlerServer(p), http.MethodPost, "/records", MediaType, body)
	if !reflect.DeepEqual(p.changes, &sent) {
		t.Fatalf("provider got %+v for %s", p.changes, body)
	}
}

// One Ingress can list thousands of hosts, and each of them plans two records.
// Refusing the batch would stop DNS changes for every name in the cluster.
func TestApplyChangesAcceptsAnIngressWithThousandsOfHosts(t *testing.T) {
	const hosts = 13_000
	records := `{"dnsName":"h12345.example.com","targets":["192.0.2.1"],"recordType":"A","recordTTL":600,"labels":{"owner":"ci","resource":"ingress/team/shop"}},` +
		`{"dnsName":"external-dns-a.h12345.example.com","targets":["\"heritage=external-dns,external-dns/owner=ci,external-dns/resource=ingress/team/shop\""],"recordType":"TXT","labels":{"ownedRecord":"h12345.example.com"}}`
	body := `{"create":[` + strings.Repeat(records+",", hosts-1) + records + `]}`
	p := &fakeProvider{}
	rr := serveAPI(newHandlerServer(p), http.MethodPost, "/records", MediaType, []byte(body))
	if rr.Code != http.StatusNoContent || len(p.changes.Create) != 2*hosts {
		t.Fatalf("status=%d for a request of %d bytes: %s", rr.Code, len(body), rr.Body.String())
	}
}

// ExternalDNS sends the endpoints of every zone in the cluster. It drops those
// of other zones itself later on, so sending them back would only cost memory.
func TestAdjustEndpointsDropsForeignNames(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	foreign := endpoint.NewEndpointWithTTL("app.other.test", endpoint.RecordTypeA, 60, "192.0.2.1")
	mine := endpoint.NewEndpointWithTTL("app.example.com", endpoint.RecordTypeA, 60, "192.0.2.2")
	mine.Labels[endpoint.ResourceLabelKey] = "ingress/tenant/app"
	body, err := json.Marshal([]*endpoint.Endpoint{foreign, mine})
	if err != nil {
		t.Fatal(err)
	}
	rr := serveAPI(s, http.MethodPost, "/adjustendpoints", MediaType, body)
	var got []*endpoint.Endpoint
	mine.RecordTTL = 600
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || len(got) != 1 || !endpoint.Equal(got[0], mine) {
		t.Fatalf("status=%d endpoints=%+v err=%v, want only %+v", rr.Code, got, err, mine)
	}
}

// Names of other zones cost nothing, but those of this zone have to be kept.
// Dropping some would delete their records, so too many are refused as a whole.
func TestAdjustEndpointsBoundsOnlyTheNamesOfThisZone(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	list := func(name string) []byte {
		ep := fmt.Sprintf(`{"dnsName":%q,"targets":["192.0.2.1"],"recordType":"A"}`, name)
		return []byte("[" + strings.Repeat(ep+",", maxOwnEndpointsBytes/len(ep)+1) + ep + "]")
	}
	for name, want := range map[string]int{
		"app.other.test":  http.StatusOK,
		"app.example.com": http.StatusInsufficientStorage,
	} {
		rr := serveAPI(s, http.MethodPost, "/adjustendpoints", MediaType, list(name))
		if rr.Code != want {
			t.Errorf("%s: status = %d, want %d", name, rr.Code, want)
		}
	}
}

// Adjusting makes endpoints longer. ExternalDNS exits when an answer is longer
// than it accepts, but tries again after an error.
func TestAdjustEndpointsRefusesToSendTooLongAnAnswer(t *testing.T) {
	p := &fakeProvider{adjusted: []*endpoint.Endpoint{{DNSName: strings.Repeat("a", maxEndpointsBytes)}}}
	rr := serveAPI(newHandlerServer(p), http.MethodPost, "/adjustendpoints", MediaType, []byte(`[]`))
	if rr.Code != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInsufficientStorage)
	}
}

func TestReadinessFollowsTheZoneButIgnoresABusyProvider(t *testing.T) {
	p := &fakeProvider{}
	var changes []bool
	s := New(Config{Provider: p, OnReadyChange: func(ready bool) { changes = append(changes, ready) }})
	check := s.readinessCheck(context.Background())
	set := func(err error) {
		p.mu.Lock()
		p.recordsErr = err
		p.mu.Unlock()
	}
	busy := fmt.Errorf("check: %w", providerimpl.ErrBusy)

	steps := []struct {
		name string
		err  error
		want bool
	}{
		{"busy before the first check proves nothing", busy, false},
		{"zone readable", nil, true},
		{"a long write is not an outage", busy, true},
		{"zone unreadable", errors.New("zone unavailable"), false},
		{"busy does not hide the outage", busy, false},
		{"recovered", nil, true},
	}
	for _, step := range steps {
		set(step.err)
		check()
		if got := s.ready.Load(); got != step.want {
			t.Fatalf("%s: ready = %t, want %t", step.name, got, step.want)
		}
		if got := s.metrics.ready.Load() == 1; got != step.want {
			t.Fatalf("%s: ready metric = %t, want %t", step.name, got, step.want)
		}
	}
	if want := []bool{true, false, true}; !reflect.DeepEqual(changes, want) {
		t.Fatalf("readiness changes = %v, want %v", changes, want)
	}
}

func TestReadinessLoopChecksAtOnceAndStops(t *testing.T) {
	readyChange := make(chan bool, 1)
	s := New(Config{Provider: &fakeProvider{}, OnReadyChange: func(ready bool) { readyChange <- ready }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.checkReadiness(ctx)
		close(done)
	}()
	select {
	case ready := <-readyChange:
		if !ready {
			t.Fatal("initial readiness change was false")
		}
	case <-time.After(time.Second):
		t.Fatal("readiness check did not run at startup")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("readiness loop did not stop with its context")
	}
}

func TestHeldNamesMetricFollowsReconciliations(t *testing.T) {
	p := &fakeProvider{}
	s := newHandlerServer(p)
	held := &providerimpl.HeldError{Names: []providerimpl.HeldName{
		{Name: "a.example.com", Err: errors.New("bad")}, {Name: "b.example.com", Err: errors.New("bad")},
	}}
	adjust := func() { serveAPI(s, http.MethodPost, "/adjustendpoints", MediaType, []byte(`[]`)) }
	apply := func(err error) {
		p.applyErr = err
		serveAPI(s, http.MethodPost, "/records", MediaType, []byte(`{}`))
	}
	expect := func(when string, want int) {
		t.Helper()
		line := fmt.Sprintf("\nedns_porkbun_held_names %d\n", want)
		if body := serveOps(s, http.MethodGet, "/metrics").Body.String(); !strings.Contains(body, line) {
			t.Fatalf("%s: metrics do not contain %q", when, strings.TrimSpace(line))
		}
	}

	expect("before the first reconciliation", 0)
	adjust()
	apply(held)
	expect("two names held", 2)
	adjust()
	expect("while the next reconciliation is under way", 2)
	apply(errors.Join(context.DeadlineExceeded, held))
	expect("held again in a batch that also timed out", 2)
	adjust()
	apply(context.DeadlineExceeded)
	expect("a batch that failed as a whole says nothing about names", 2)
	adjust()
	apply(nil)
	expect("everything applied", 0)

	adjust()
	apply(held)
	adjust()
	serveAPI(s, http.MethodPost, "/records", MediaType, []byte(`{`))
	adjust()
	expect("there were changes, but they could not be read", 2)

	apply(held)
	p.adjustErr = errors.New("unavailable")
	adjust() // ExternalDNS stops here and plans nothing
	p.adjustErr = nil
	adjust()
	expect("a reconciliation ended early", 2)

	adjust()
	apply(held)
	adjust() // the offending object was deleted, so there is nothing to apply
	adjust()
	expect("a reconciliation passed with nothing to change", 0)
}

// Changes that never reach the provider were not applied either.
func TestRefusedChangesCountAsApplyErrors(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	for i, body := range []string{`{`, `{"create":"` + strings.Repeat("x", maxChangesBytes) + `"}`} {
		rr := serveAPI(s, http.MethodPost, "/records", MediaType, []byte(body))
		if got := s.metrics.applyErrors.Load(); got != uint64(i+1) {
			t.Errorf("%d apply errors after a request answered with %d, want %d", got, rr.Code, i+1)
		}
	}
}

func TestServerDefaultsAreSidecarSafe(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	if s.apiServer.Addr != "127.0.0.1:8888" {
		t.Fatalf("webhook address = %q", s.apiServer.Addr)
	}
	if s.apiServer.WriteTimeout != 0 {
		t.Fatalf("write timeout = %s, want disabled", s.apiServer.WriteTimeout)
	}
}

// The chart's probes and ServiceMonitor depend on these three.
func TestOpsEndpoints(t *testing.T) {
	p := &fakeProvider{}
	s := newHandlerServer(p)
	if rr := serveOps(s, http.MethodGet, "/healthz"); rr.Code != http.StatusOK {
		t.Errorf("/healthz = %d before the zone was read, want 200: restarting would not help", rr.Code)
	}
	if rr := serveOps(s, http.MethodGet, "/readyz"); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d before the zone was read, want 503", rr.Code)
	}
	check := s.readinessCheck(context.Background())
	check()
	if rr := serveOps(s, http.MethodGet, "/readyz"); rr.Code != http.StatusOK {
		t.Errorf("/readyz = %d with a readable zone, want 200", rr.Code)
	}
	p.applyErr = errors.New("refused")
	serveAPI(s, http.MethodPost, "/records", MediaType, []byte(`{}`))
	metrics := serveOps(s, http.MethodGet, "/metrics")
	for _, line := range []string{"edns_porkbun_ready 1", "edns_porkbun_apply_errors_total 1"} {
		if metrics.Code != http.StatusOK || !strings.Contains(metrics.Body.String(), "\n"+line+"\n") {
			t.Errorf("/metrics = %d without %q", metrics.Code, line)
		}
	}
	p.recordsErr = errors.New("zone unavailable")
	check()
	if rr := serveOps(s, http.MethodGet, "/readyz"); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d with an unreadable zone, want 503", rr.Code)
	}
	if rr := serveOps(s, http.MethodGet, "/healthz"); rr.Code != http.StatusOK {
		t.Errorf("/healthz = %d during an outage, want 200", rr.Code)
	}
}

func TestOpsRootRejectsUnknownPathsAndMethods(t *testing.T) {
	s := newHandlerServer(&fakeProvider{})
	if rr := serveOps(s, http.MethodGet, "/not-a-probe"); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown ops path status=%d body=%s", rr.Code, rr.Body.String())
	}
	if rr := serveOps(s, http.MethodPost, "/"); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("ops root POST status=%d body=%s", rr.Code, rr.Body.String())
	}
	if rr := serveOps(s, http.MethodGet, "/"); rr.Code != http.StatusOK {
		t.Fatalf("ops root GET status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestRunStopsCleanlyWhenContextIsCanceled(t *testing.T) {
	apiAddr := freeLoopbackAddr(t)
	opsAddr := freeLoopbackAddr(t)
	s := New(Config{Provider: &fakeProvider{}, Addr: apiAddr, OpsAddr: opsAddr})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run after cleanup cancellation: %v", err)
			}
		default:
		}
	})

	waitForHTTP(t, "http://"+apiAddr+"/")
	waitForHTTP(t, "http://"+opsAddr+"/healthz")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
}

// ExternalDNS exits when its own deadline expires, so the webhook has to give up
// first and answer with a status ExternalDNS retries.
func TestApplyTimeoutAnswersBeforeTheCallerGivesUp(t *testing.T) {
	p := &fakeProvider{applying: make(chan struct{}, 1), filter: endpoint.NewDomainFilter([]string{"example.com"})}
	s := New(Config{Provider: p, ApplyTimeout: 20 * time.Millisecond})
	rr := serveAPI(s, http.MethodPost, "/records", MediaType, []byte(`{}`))
	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusGatewayTimeout)
	}
}

// A canceled write still finishes the DNS name it is working on. The process
// must not end before that, or the name is left half done.
func TestShutdownCancelsAWriteAtOnceAndWaitsForIt(t *testing.T) {
	apiAddr := freeLoopbackAddr(t)
	p := &fakeProvider{applying: make(chan struct{}, 1), finishing: make(chan struct{})}
	s := New(Config{Provider: p, Addr: apiAddr, OpsAddr: freeLoopbackAddr(t)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	status := make(chan int, 1)
	go func() {
		for {
			resp, err := http.Post("http://"+apiAddr+"/records", MediaType, strings.NewReader(`{}`))
			if err != nil {
				time.Sleep(5 * time.Millisecond) // not listening yet
				continue
			}
			_ = resp.Body.Close()
			status <- resp.StatusCode
			return
		}
	}()
	<-p.applying
	cancel()
	select {
	case err := <-done:
		t.Fatalf("Run() = %v while a write was still running", err)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-p.finishing:
	case <-time.After(2 * time.Second):
		t.Fatal("the running write was not canceled")
	}
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v, want a clean stop", err)
	}
	if got := <-status; got != http.StatusServiceUnavailable {
		t.Fatalf("interrupted write answered %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestRunBindFailureStopsSiblingServer(t *testing.T) {
	blocked, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocked.Close() })
	opsAddr := freeLoopbackAddr(t)
	s := New(Config{Provider: &fakeProvider{}, Addr: blocked.Addr().String(), OpsAddr: opsAddr})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "webhook server") {
			t.Fatalf("Run bind error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after listener bind failure")
	}

	conn, err := net.DialTimeout("tcp", opsAddr, 100*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatal("ops sibling is still accepting connections after webhook bind failure")
	}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func waitForHTTP(t *testing.T, url string) {
	t.Helper()
	client := &http.Client{Timeout: 100 * time.Millisecond}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server did not become ready at %s", url)
}

// ExternalDNS's deadline starts with the request, not when it has been read.
func TestApplyTimeoutIncludesReadingTheRequest(t *testing.T) {
	p := &fakeProvider{}
	s := New(Config{Provider: p, ApplyTimeout: 20 * time.Millisecond})
	body, slow := io.Pipe()
	go func() {
		time.Sleep(60 * time.Millisecond)
		_, _ = io.WriteString(slow, `{"create":[]}`)
		_ = slow.Close()
	}()
	req := httptest.NewRequest(http.MethodPost, "/records", body)
	req.Header.Set("Content-Type", MediaType)
	s.apiServer.Handler.ServeHTTP(httptest.NewRecorder(), req)
	if p.ctxErr == nil {
		t.Error("the batch started with its full time, although reading the request had used it up")
	}
}

func TestHeldNamesMetricIncludesNamesWithoutAChange(t *testing.T) {
	p := &fakeProvider{onHold: 3}
	s := newHandlerServer(p)
	serveAPI(s, http.MethodPost, "/adjustendpoints", MediaType, []byte(`[]`))
	if got := s.metrics.heldNames.Load(); got != 3 {
		t.Errorf("held names = %d after a cycle without changes, want 3", got)
	}
}
