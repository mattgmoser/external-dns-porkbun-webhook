package webhook

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/pkg/apis/externaldns"
	"sigs.k8s.io/external-dns/plan"
	externalprovider "sigs.k8s.io/external-dns/provider"
	upstreamwebhook "sigs.k8s.io/external-dns/provider/webhook"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
	providerimpl "github.com/mattgmoser/external-dns-porkbun-webhook/provider"
)

// This exercises our handlers through the client shipped by the exact
// ExternalDNS version in go.mod. It catches wire-protocol drift that isolated
// handler tests cannot, including negotiation headers and response codes.
func TestExternalDNSClientCompatibility(t *testing.T) {
	p := &fakeProvider{records: []*endpoint.Endpoint{{
		DNSName:    "app.example.com",
		RecordType: endpoint.RecordTypeA,
		Targets:    endpoint.Targets{"192.0.2.1"},
		RecordTTL:  endpoint.TTL(600),
	}}}
	s := newHandlerServer(p)
	httpServer := httptest.NewServer(s.apiServer.Handler)
	t.Cleanup(httpServer.Close)

	cfg := &externaldns.Config{
		WebhookProviderURL:          httpServer.URL,
		WebhookProviderReadTimeout:  2 * time.Second,
		WebhookProviderWriteTimeout: 2 * time.Second,
	}
	client, err := upstreamwebhook.New(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("negotiate with ExternalDNS client: %v", err)
	}
	if !client.GetDomainFilter().Match("app.example.com") {
		t.Fatal("negotiated domain filter does not match app.example.com")
	}

	records, err := client.Records(context.Background())
	if err != nil {
		t.Fatalf("ExternalDNS Records: %v", err)
	}
	if len(records) != 1 || records[0].DNSName != "app.example.com" {
		t.Fatalf("ExternalDNS Records = %#v", records)
	}

	changes := &plan.Changes{Create: []*endpoint.Endpoint{{
		DNSName:    "new.example.com",
		RecordType: endpoint.RecordTypeA,
		Targets:    endpoint.Targets{"192.0.2.2"},
		RecordTTL:  endpoint.TTL(600),
	}}}
	if err := client.ApplyChanges(context.Background(), changes); err != nil {
		t.Fatalf("ExternalDNS ApplyChanges: %v", err)
	}
	p.mu.Lock()
	applied := p.changes
	p.mu.Unlock()
	if applied == nil || len(applied.Create) != 1 || applied.Create[0].DNSName != "new.example.com" {
		t.Fatalf("applied changes = %#v", applied)
	}

	adjusted, err := client.AdjustEndpoints([]*endpoint.Endpoint{{
		DNSName:    "new.example.com",
		RecordType: endpoint.RecordTypeA,
		Targets:    endpoint.Targets{"192.0.2.2"},
		RecordTTL:  endpoint.TTL(60),
	}})
	if err != nil {
		t.Fatalf("ExternalDNS AdjustEndpoints: %v", err)
	}
	if len(adjusted) != 1 || adjusted[0].RecordTTL != endpoint.TTL(600) {
		t.Fatalf("adjusted endpoints = %#v", adjusted)
	}
}

// The ExternalDNS client keeps each endpoint's source objects in a map keyed
// by Endpoint.Key() and re-attaches them by the Key of each adjusted endpoint.
// If AdjustEndpoints rewrote the name, the object would lose its RecordReady
// and RecordError events and its DNSEndpoint status, although the record itself
// would still be written.
func TestExternalDNSClientKeepsRefObjectsThroughAdjustEndpoints(t *testing.T) {
	prov, err := providerimpl.New(providerimpl.Config{APIKey: "k", SecretAPIKey: "s", Domain: "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(New(Config{Provider: prov}).apiServer.Handler)
	t.Cleanup(httpServer.Close)

	cfg := &externaldns.Config{
		WebhookProviderURL:          httpServer.URL,
		WebhookProviderReadTimeout:  2 * time.Second,
		WebhookProviderWriteTimeout: 2 * time.Second,
	}
	client, err := upstreamwebhook.New(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("negotiate with ExternalDNS client: %v", err)
	}

	for _, name := range []string{"app.example.com", "App.Example.com", "app.example.com."} {
		t.Run(name, func(t *testing.T) {
			desired := (&endpoint.Endpoint{
				DNSName:    name,
				RecordType: endpoint.RecordTypeA,
				Targets:    endpoint.Targets{"192.0.2.1"},
				RecordTTL:  endpoint.TTL(60),
			}).WithRefObject(endpoint.NewObjectRef("Service", "v1", "default", "app", "uid", "service"))

			adjusted, err := client.AdjustEndpoints([]*endpoint.Endpoint{desired})
			if err != nil {
				t.Fatalf("ExternalDNS AdjustEndpoints: %v", err)
			}
			if len(adjusted) != 1 {
				t.Fatalf("adjusted %d endpoints, want 1", len(adjusted))
			}
			if refs := adjusted[0].RefObjects(); len(refs) != 1 {
				t.Fatalf("adjusted endpoint %q kept %d source objects, want 1", adjusted[0].DNSName, len(refs))
			}
			if adjusted[0].RecordTTL != endpoint.TTL(600) {
				t.Fatalf("adjusted TTL = %d, want 600", adjusted[0].RecordTTL)
			}
		})
	}
}

func TestExternalDNSClientErrorClassification(t *testing.T) {
	p := &fakeProvider{}
	s := newHandlerServer(p)
	httpServer := httptest.NewServer(s.apiServer.Handler)
	t.Cleanup(httpServer.Close)

	cfg := &externaldns.Config{
		WebhookProviderURL:          httpServer.URL,
		WebhookProviderReadTimeout:  2 * time.Second,
		WebhookProviderWriteTimeout: 2 * time.Second,
	}
	client, err := upstreamwebhook.New(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	changes := &plan.Changes{Create: []*endpoint.Endpoint{{
		DNSName: "new.example.com", RecordType: endpoint.RecordTypeA, Targets: endpoint.Targets{"192.0.2.2"},
	}}}

	p.applyErr = &porkbun.APIError{HTTPStatus: 429, Message: "backend detail", Retryable: true}
	err = client.ApplyChanges(context.Background(), changes)
	if !errors.Is(err, externalprovider.SoftError) {
		t.Fatalf("backend error = %v, want ExternalDNS soft error", err)
	}

	p.applyErr = &providerimpl.ValidationError{Err: errors.New("outside zone")}
	err = client.ApplyChanges(context.Background(), changes)
	if err == nil || errors.Is(err, externalprovider.SoftError) {
		t.Fatalf("validation error = %v, want hard ExternalDNS error", err)
	}
	// ExternalDNS exits on a hard error, so holding one bad name must be soft.
	p.applyErr = &providerimpl.HeldError{Names: []providerimpl.HeldName{{
		Name: "new.example.com", Err: &providerimpl.ValidationError{Err: errors.New("bad target")},
	}}}
	err = client.ApplyChanges(context.Background(), changes)
	if !errors.Is(err, externalprovider.SoftError) {
		t.Fatalf("held name = %v, want ExternalDNS soft error", err)
	}
}

// ExternalDNS reads a successful empty answer as "nothing is there" or "nothing
// is wanted". With policy=sync the second one deletes every record it owns, so
// a failure must never look like success. It must also be soft: a Porkbun
// outage is no reason for ExternalDNS to exit.
func TestExternalDNSClientSeesFailuresAsSoftErrors(t *testing.T) {
	p := &fakeProvider{}
	httpServer := httptest.NewServer(newHandlerServer(p).apiServer.Handler)
	t.Cleanup(httpServer.Close)
	client, err := upstreamwebhook.New(context.Background(), &externaldns.Config{
		WebhookProviderURL:          httpServer.URL,
		WebhookProviderReadTimeout:  2 * time.Second,
		WebhookProviderWriteTimeout: 2 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	p.adjustErr = errors.New("cannot adjust")
	eps, err := client.AdjustEndpoints([]*endpoint.Endpoint{endpoint.NewEndpoint("a.example.com", endpoint.RecordTypeA, "192.0.2.1")})
	if !errors.Is(err, externalprovider.SoftError) {
		t.Errorf("failed AdjustEndpoints gave %d endpoints and error %v, want a soft error", len(eps), err)
	}
	for name, failure := range map[string]error{
		"outage":      &porkbun.APIError{HTTPStatus: 503, Retryable: true},
		"revoked key": &porkbun.APIError{HTTPStatus: 403, Code: "INVALID_API_KEYS_001"},
		"unexpected":  errors.New("something else"),
	} {
		p.recordsErr = failure
		eps, err := client.Records(context.Background())
		if !errors.Is(err, externalprovider.SoftError) {
			t.Errorf("%s: Records gave %d endpoints and error %v, want a soft error", name, len(eps), err)
		}
	}
}

// AdjustEndpoints receives every endpoint in the cluster on every cycle, and a
// failed request is fatal to ExternalDNS. One tenant's bad annotation must
// therefore come back as it was, beside everyone else's adjusted endpoints.
func TestExternalDNSClientSurvivesInvalidEndpoint(t *testing.T) {
	prov, err := providerimpl.New(providerimpl.Config{APIKey: "k", SecretAPIKey: "s", Domain: "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(New(Config{Provider: prov}).apiServer.Handler)
	t.Cleanup(httpServer.Close)
	client, err := upstreamwebhook.New(context.Background(), &externaldns.Config{
		WebhookProviderURL:          httpServer.URL,
		WebhookProviderReadTimeout:  2 * time.Second,
		WebhookProviderWriteTimeout: 2 * time.Second,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	bad := endpoint.NewEndpoint("bad.example.com", endpoint.RecordTypeCNAME, "one.example.net", "two.example.net")
	good := endpoint.NewEndpointWithTTL("good.example.com", endpoint.RecordTypeA, 60, "192.0.2.1")
	adjusted, err := client.AdjustEndpoints([]*endpoint.Endpoint{bad, good})
	if err != nil {
		t.Fatalf("one invalid endpoint failed the request, which makes ExternalDNS exit: %v", err)
	}
	if len(adjusted) != 2 || !endpoint.Equal(adjusted[0], bad) {
		t.Fatalf("invalid endpoint did not come back unchanged: %+v", adjusted)
	}
	if adjusted[1].RecordTTL != 600 {
		t.Fatalf("valid endpoint was not adjusted: %+v", adjusted[1])
	}
}
