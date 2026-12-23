package provider

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/pkg/apis/externaldns"
	"sigs.k8s.io/external-dns/plan"
	txtregistry "sigs.k8s.io/external-dns/registry/txt"
)

// upstreamProviderAdapter models what the ExternalDNS webhook client exposes
// to its registry. The concrete provider returns *DomainFilter for the webhook
// server, whereas ExternalDNS's in-process Provider interface returns the
// DomainFilterInterface abstraction.
type upstreamProviderAdapter struct {
	provider *Provider
}

func (a upstreamProviderAdapter) Records(ctx context.Context) ([]*endpoint.Endpoint, error) {
	return a.provider.Records(ctx)
}

func (a upstreamProviderAdapter) ApplyChanges(ctx context.Context, changes *plan.Changes) error {
	return a.provider.ApplyChanges(ctx, changes)
}

func (a upstreamProviderAdapter) AdjustEndpoints(endpoints []*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	return a.provider.AdjustEndpoints(endpoints)
}

func (a upstreamProviderAdapter) GetDomainFilter() endpoint.DomainFilterInterface {
	return a.provider.GetDomainFilter()
}

// TestExternalDNSV023TXTRegistryIntegration exercises the exact registry
// implementation bundled with ExternalDNS v0.23. It protects integration
// boundaries that provider-only tests cannot see: inherited ALIAS metadata,
// apex-safe TXT names, and valid ownership names for wildcard records.
func TestExternalDNSV023TXTRegistryIntegration(t *testing.T) {
	tests := []struct {
		name          string
		dnsName       string
		explicitAlias bool
		wantAlias     bool
		porkbunType   string
		ownershipName string
	}{
		{
			name:          "non-apex explicit alias",
			dnsName:       "www.example.com",
			explicitAlias: true,
			wantAlias:     true,
			porkbunType:   "ALIAS",
			ownershipName: "external-dns-cname.www.example.com",
		},
		{
			name:          "apex automatic alias",
			dnsName:       "example.com",
			wantAlias:     true,
			porkbunType:   "ALIAS",
			ownershipName: "external-dns-cname.example.com",
		},
		{
			name:          "wildcard CNAME",
			dnsName:       "*.example.com",
			porkbunType:   endpoint.RecordTypeCNAME,
			ownershipName: "external-dns-cname._wildcard.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakePorkbun()
			prov := newTestProvider(t, fake)
			registry, err := txtregistry.New(&externaldns.Config{
				TXTOwnerID:             "registry-integration-test",
				TXTPrefix:              "external-dns-%{record_type}.",
				TXTWildcardReplacement: "_wildcard",
				ManagedDNSRecordTypes:  []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
			}, upstreamProviderAdapter{provider: prov})
			if err != nil {
				t.Fatal(err)
			}

			desired := endpoint.NewEndpoint(tt.dnsName, endpoint.RecordTypeCNAME, "target.example.net")
			if tt.explicitAlias {
				desired.SetProviderSpecificProperty(providerSpecificAlias, "true")
			}
			adjusted, err := registry.AdjustEndpoints([]*endpoint.Endpoint{desired})
			if err != nil {
				t.Fatal(err)
			}
			alias, hasAlias := adjusted[0].GetProviderSpecificProperty(providerSpecificAlias)
			if tt.wantAlias && (!hasAlias || alias != "true") {
				t.Fatalf("adjusted endpoint did not request ALIAS: %+v", adjusted[0])
			}
			if !tt.wantAlias && hasAlias {
				t.Fatalf("ordinary CNAME unexpectedly requested ALIAS: %+v", adjusted[0])
			}

			// ExternalDNS calls Records before ApplyChanges on every reconciliation.
			if _, err := registry.Records(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: adjusted}); err != nil {
				t.Fatal(err)
			}

			fake.mu.Lock()
			if len(fake.records) != 2 {
				fake.mu.Unlock()
				t.Fatalf("created %d records, want ALIAS plus ownership TXT", len(fake.records))
			}
			var foundPrimary, foundOwnership bool
			for _, record := range fake.records {
				switch {
				case record.Name == tt.dnsName && record.Type == tt.porkbunType && record.Content == "target.example.net":
					foundPrimary = true
				case record.Name == tt.ownershipName && record.Type == endpoint.RecordTypeTXT:
					foundOwnership = true
				}
			}
			fake.mu.Unlock()
			if !foundPrimary || !foundOwnership {
				t.Fatalf("missing primary or ownership TXT: primary=%t ownership=%t", foundPrimary, foundOwnership)
			}

			current, err := registry.Records(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(current) != 1 || current[0].DNSName != tt.dnsName || current[0].RecordType != endpoint.RecordTypeCNAME {
				t.Fatalf("registry did not reconstruct the owned CNAME view: %+v", current)
			}
			alias, hasAlias = current[0].GetProviderSpecificProperty(providerSpecificAlias)
			if tt.wantAlias && (!hasAlias || alias != "true") {
				t.Fatalf("registry round trip lost ALIAS metadata: %+v", current[0])
			}
			if !tt.wantAlias && hasAlias {
				t.Fatalf("registry round trip added ALIAS metadata: %+v", current[0])
			}
			if owner := current[0].Labels[endpoint.OwnerLabelKey]; owner != "registry-integration-test" {
				t.Fatalf("registry round trip lost ownership: %q", owner)
			}

			steadyDesired := endpoint.NewEndpoint(tt.dnsName, endpoint.RecordTypeCNAME, "target.example.net")
			if tt.explicitAlias {
				steadyDesired.SetProviderSpecificProperty(providerSpecificAlias, "true")
			}
			steadyDesired, err = singleAdjustedEndpoint(registry, steadyDesired)
			if err != nil {
				t.Fatal(err)
			}
			steadyPlan := (&plan.Plan{
				Current: current, Desired: []*endpoint.Endpoint{steadyDesired},
				Policies: []plan.Policy{&plan.UpsertOnlyPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeCNAME},
				OwnerID: "registry-integration-test",
			}).Calculate()
			if countPlanChanges(steadyPlan.Changes) != 0 {
				t.Fatalf("registry round trip did not converge: %+v", steadyPlan.Changes)
			}

			if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err != nil {
				t.Fatal(err)
			}
			assertFakeRecordTypes(t, fake, map[string]int{})
		})
	}
}

type endpointAdjuster interface {
	AdjustEndpoints([]*endpoint.Endpoint) ([]*endpoint.Endpoint, error)
}

func singleAdjustedEndpoint(registry endpointAdjuster, ep *endpoint.Endpoint) (*endpoint.Endpoint, error) {
	adjusted, err := registry.AdjustEndpoints([]*endpoint.Endpoint{ep})
	if err != nil {
		return nil, err
	}
	return adjusted[0], nil
}

func TestNormalizeExternalDNSRegistryMetadata(t *testing.T) {
	t.Run("ownership TXT drops inherited alias", func(t *testing.T) {
		ep := endpoint.NewEndpoint("external-dns-cname.www.example.com", endpoint.RecordTypeTXT, "heritage=external-dns")
		ep.Labels[endpoint.OwnedRecordLabelKey] = "www.example.com"
		ep.SetProviderSpecificProperty(providerSpecificAlias, "true")
		if err := normalizeProviderSpecific(ep, true); err != nil {
			t.Fatal(err)
		}
		if len(ep.ProviderSpecific) != 0 {
			t.Fatalf("ownership TXT retained copied provider metadata: %+v", ep.ProviderSpecific)
		}
	})

	t.Run("ordinary TXT still rejects alias", func(t *testing.T) {
		ep := endpoint.NewEndpoint("user.example.com", endpoint.RecordTypeTXT, "value")
		ep.SetProviderSpecificProperty(providerSpecificAlias, "true")
		if err := normalizeProviderSpecific(ep, true); err == nil {
			t.Fatal("ordinary TXT endpoint accepted alias metadata")
		}
	})

	t.Run("ownership TXT still rejects unknown metadata", func(t *testing.T) {
		ep := endpoint.NewEndpoint("external-dns-cname.www.example.com", endpoint.RecordTypeTXT, "heritage=external-dns")
		ep.Labels[endpoint.OwnedRecordLabelKey] = "www.example.com"
		ep.SetProviderSpecificProperty("unknown/property", "true")
		if err := normalizeProviderSpecific(ep, true); err == nil {
			t.Fatal("ownership TXT accepted unknown provider metadata")
		}
	})

	t.Run("ownership TXT validates inherited alias", func(t *testing.T) {
		ep := endpoint.NewEndpoint("external-dns-cname.www.example.com", endpoint.RecordTypeTXT, "heritage=external-dns")
		ep.Labels[endpoint.OwnedRecordLabelKey] = "www.example.com"
		ep.SetProviderSpecificProperty(providerSpecificAlias, "sometimes")
		if err := normalizeProviderSpecific(ep, true); err == nil {
			t.Fatal("ownership TXT accepted an invalid inherited alias value")
		}
	})

	t.Run("current endpoint drops force-update", func(t *testing.T) {
		ep := endpoint.NewEndpoint("www.example.com", endpoint.RecordTypeCNAME, "target.example.net")
		ep.SetProviderSpecificProperty(providerSpecificTXTForceUpdate, "true")
		if err := normalizeProviderSpecific(ep, false); err != nil {
			t.Fatal(err)
		}
		if len(ep.ProviderSpecific) != 0 {
			t.Fatalf("force-update marker was not consumed: %+v", ep.ProviderSpecific)
		}
	})

	t.Run("desired endpoint rejects force-update", func(t *testing.T) {
		ep := endpoint.NewEndpoint("www.example.com", endpoint.RecordTypeCNAME, "target.example.net")
		ep.SetProviderSpecificProperty(providerSpecificTXTForceUpdate, "true")
		if err := normalizeProviderSpecific(ep, true); err == nil {
			t.Fatal("desired endpoint accepted registry-internal force-update marker")
		}
	})
}

// ExternalDNS v0.23 marks a current endpoint with txt/force-update when it
// finds only the legacy ownership name. Exercise that migration end to end:
// the marker must survive the registry/planner boundary, be consumed by the
// provider, and result in the missing type-qualified ownership TXT record.
func TestExternalDNSV023TXTRegistryForceUpdateRepair(t *testing.T) {
	const ownerID = "registry-force-update-test"
	fake := newFakePorkbun()
	fake.seed(
		porkbun.Record{
			Name: "repair.example.com", Type: endpoint.RecordTypeCNAME,
			Content: "target.example.net", TTL: "600",
		},
		porkbun.Record{
			// Before v0.12, the ownership name omitted the record type that
			// v0.23 inserts after a literal prefix.
			Name: "external-dns-repair.example.com", Type: endpoint.RecordTypeTXT,
			Content: endpoint.Labels{endpoint.OwnerLabelKey: ownerID}.SerializePlain(false), TTL: "600",
		},
	)
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            ownerID,
		TXTPrefix:             "external-dns-",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 {
		t.Fatalf("registry returned %d endpoints, want the owned CNAME", len(current))
	}
	if marker, ok := current[0].GetProviderSpecificProperty(providerSpecificTXTForceUpdate); !ok || marker != "true" {
		t.Fatalf("v0.23 registry did not request TXT repair: %+v", current[0])
	}

	desired, err := singleAdjustedEndpoint(registry,
		endpoint.NewEndpoint("repair.example.com", endpoint.RecordTypeCNAME, "target.example.net"))
	if err != nil {
		t.Fatal(err)
	}
	repairPlan := (&plan.Plan{
		Current: current, Desired: []*endpoint.Endpoint{desired},
		Policies: []plan.Policy{&plan.UpsertOnlyPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeCNAME},
		OwnerID: ownerID,
	}).Calculate()
	if countPlanChanges(repairPlan.Changes) == 0 {
		t.Fatal("planner ignored the v0.23 TXT force-update marker")
	}
	fake.failCreateType.Store(endpoint.RecordTypeTXT)
	if err := registry.ApplyChanges(context.Background(), repairPlan.Changes); err == nil {
		t.Fatal("forced ownership repair failure unexpectedly succeeded")
	}
	fake.failCreateType.Store("")
	// The old ownership record still protects the name, so it is simply planned
	// again.
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := registry.ApplyChanges(context.Background(), repairPlan.Changes); err != nil {
		t.Fatalf("retry of the ownership repair: %v", err)
	}

	fake.mu.Lock()
	var newFormatCount int
	for _, record := range fake.records {
		if record.Name == "external-dns-cname-repair.example.com" && record.Type == endpoint.RecordTypeTXT {
			newFormatCount++
		}
	}
	fake.mu.Unlock()
	if newFormatCount != 1 {
		t.Fatalf("new-format ownership TXT count = %d, want 1", newFormatCount)
	}

	current, err = registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 {
		t.Fatalf("registry returned %d endpoints after repair, want 1", len(current))
	}
	if _, ok := current[0].GetProviderSpecificProperty(providerSpecificTXTForceUpdate); ok {
		t.Fatalf("force-update marker remained after repair: %+v", current[0])
	}
	steadyDesired, err := singleAdjustedEndpoint(registry,
		endpoint.NewEndpoint("repair.example.com", endpoint.RecordTypeCNAME, "target.example.net"))
	if err != nil {
		t.Fatal(err)
	}
	steadyPlan := (&plan.Plan{
		Current: current, Desired: []*endpoint.Endpoint{steadyDesired},
		Policies: []plan.Policy{&plan.UpsertOnlyPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeCNAME},
		OwnerID: ownerID,
	}).Calculate()
	if countPlanChanges(steadyPlan.Changes) != 0 {
		t.Fatalf("repaired registry did not converge: %+v", steadyPlan.Changes)
	}
}

func TestExternalDNSV023TXTRegistryOwnershipFailurePreventsPrimaryCreate(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-failure-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}
	desired := endpoint.NewEndpoint("blocked.example.com", endpoint.RecordTypeCNAME, "target.example.net")
	desired.SetProviderSpecificProperty(providerSpecificAlias, "true")
	adjusted, err := registry.AdjustEndpoints([]*endpoint.Endpoint{desired})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}

	fake.failCreateType.Store(endpoint.RecordTypeTXT)
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: adjusted}); err == nil {
		t.Fatal("forced ownership-TXT failure unexpectedly succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

// ExternalDNS deliberately does not adopt an existing record without its TXT
// owner marker. Prove that a failed primary create conditionally rolls back the
// newly-created ownership half, then that v0.23 can retry the clean pair.
func TestExternalDNSV023TXTRegistryPartialCreateRecovery(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-recovery-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	desired := endpoint.NewEndpoint("recover.example.com", endpoint.RecordTypeCNAME, "target.example.net")
	desired.SetProviderSpecificProperty(providerSpecificAlias, "true")
	adjusted, err := registry.AdjustEndpoints([]*endpoint.Endpoint{desired})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}

	fake.failCreateType.Store("ALIAS")
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: adjusted}); err == nil {
		t.Fatal("forced main-record failure unexpectedly succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{})

	// Records refreshes the registry's existing-TXT index, just as a real
	// ExternalDNS reconciliation does before retrying ApplyChanges.
	fake.failCreateType.Store("")
	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 0 {
		t.Fatalf("orphan ownership TXT surfaced as a managed endpoint: %+v", current)
	}

	retryDesired := endpoint.NewEndpoint("recover.example.com", endpoint.RecordTypeCNAME, "target.example.net")
	retryDesired.SetProviderSpecificProperty(providerSpecificAlias, "true")
	adjustedRetry, err := registry.AdjustEndpoints([]*endpoint.Endpoint{retryDesired})
	if err != nil {
		t.Fatal(err)
	}
	retryPlan := (&plan.Plan{
		Current:        current,
		Desired:        adjustedRetry,
		Policies:       []plan.Policy{&plan.UpsertOnlyPolicy{}},
		ManagedRecords: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
		OwnerID:        "registry-recovery-test",
	}).Calculate()
	if len(retryPlan.Changes.Create) != 1 || retryPlan.Changes.Create[0].DNSName != "recover.example.com" {
		t.Fatalf("planner did not retry exactly the missing main record: %+v", retryPlan.Changes)
	}
	if err := registry.ApplyChanges(context.Background(), retryPlan.Changes); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{"ALIAS": 1, endpoint.RecordTypeTXT: 1})

	current, err = registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 || current[0].Labels[endpoint.OwnerLabelKey] != "registry-recovery-test" {
		t.Fatalf("registry did not recover the owned endpoint: %+v", current)
	}
}

func TestExternalDNSV023TXTRegistryPartialDeleteRecovery(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-delete-recovery-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	desired, err := singleAdjustedEndpoint(registry,
		endpoint.NewEndpoint("delete-recover.example.com", endpoint.RecordTypeA, "192.0.2.10"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: []*endpoint.Endpoint{desired}}); err != nil {
		t.Fatal(err)
	}
	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 {
		t.Fatalf("registry returned %d endpoints, want 1", len(current))
	}

	fake.failDeleteType.Store(endpoint.RecordTypeTXT)
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err == nil {
		t.Fatal("forced ownership-TXT delete failure unexpectedly succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeTXT: 1})

	// ExternalDNS cannot see an ownership record without its record. Until this
	// one is gone the name is off limits, but the rest of the zone is not.
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatalf("one ownership record that cannot be deleted blocked the zone: %v", err)
	}
	other := endpoint.NewEndpoint("other.example.com", endpoint.RecordTypeA, "192.0.2.11")
	again := endpoint.NewEndpoint("delete-recover.example.com", endpoint.RecordTypeA, "192.0.2.12")
	assertHeld(t, registry.ApplyChanges(context.Background(), &plan.Changes{Create: []*endpoint.Endpoint{again, other}}), again.DNSName)
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 2})
	fake.failDeleteType.Store("")
	if current, err = registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err != nil {
		t.Fatal(err)
	}
	current, err = registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 0 {
		t.Fatalf("registry returned endpoints after orphan cleanup: %+v", current)
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

func TestExternalDNSV023TXTRegistryPartialMultiTargetDeleteKeepsOwnership(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-multitarget-delete-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	desired, err := registry.AdjustEndpoints([]*endpoint.Endpoint{
		endpoint.NewEndpoint("multi-delete.example.com", endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: desired}); err != nil {
		t.Fatal(err)
	}
	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	fake.failDeleteContent.Store("192.0.2.2")
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err == nil {
		t.Fatal("forced second-target delete failure unexpectedly succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 1})

	fake.failDeleteContent.Store("")
	current, err = registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 || len(current[0].Targets) != 1 || current[0].Targets[0] != "192.0.2.2" {
		t.Fatalf("registry did not expose the still-owned partial RRset: %+v", current)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

func TestExternalDNSV023TXTRegistryPartialMultiTargetCreateKeepsOwnership(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-multitarget-recovery-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	desired := endpoint.NewEndpoint("multi-recover.example.com", endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2")
	adjusted, err := registry.AdjustEndpoints([]*endpoint.Endpoint{desired})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.failCreateContent.Store("192.0.2.2")
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: adjusted}); err == nil {
		t.Fatal("forced second-target failure unexpectedly succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 1})

	fake.failCreateContent.Store("")
	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 || len(current[0].Targets) != 1 {
		t.Fatalf("registry did not expose the recoverable partial RRset: %+v", current)
	}
	retryDesired := endpoint.NewEndpoint("multi-recover.example.com", endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2")
	adjustedRetry, err := registry.AdjustEndpoints([]*endpoint.Endpoint{retryDesired})
	if err != nil {
		t.Fatal(err)
	}
	retryPlan := (&plan.Plan{
		Current: current, Desired: adjustedRetry,
		Policies: []plan.Policy{&plan.UpsertOnlyPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeA},
		OwnerID: "registry-multitarget-recovery-test",
	}).Calculate()
	if len(retryPlan.Changes.UpdateNew) != 1 {
		t.Fatalf("planner did not retry the partial RRset as an update: %+v", retryPlan.Changes)
	}
	if err := registry.ApplyChanges(context.Background(), retryPlan.Changes); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 2, endpoint.RecordTypeTXT: 1})
}

func TestExternalDNSV023TXTRegistryPartialUpdateRemovesOrphan(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-update-recovery-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	initial := endpoint.NewEndpoint("update-recover.example.com", endpoint.RecordTypeCNAME, "old.example.net")
	initial.SetProviderSpecificProperty(providerSpecificAlias, "true")
	adjustedInitial, err := registry.AdjustEndpoints([]*endpoint.Endpoint{initial})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: adjustedInitial}); err != nil {
		t.Fatal(err)
	}
	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	replacement := endpoint.NewEndpoint("update-recover.example.com", endpoint.RecordTypeCNAME, "new.example.net")
	replacement.SetProviderSpecificProperty(providerSpecificAlias, "true")
	adjustedReplacement, err := registry.AdjustEndpoints([]*endpoint.Endpoint{replacement})
	if err != nil {
		t.Fatal(err)
	}
	updatePlan := (&plan.Plan{
		Current: current, Desired: adjustedReplacement,
		Policies: []plan.Policy{&plan.UpsertOnlyPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeCNAME},
		OwnerID: "registry-update-recovery-test",
	}).Calculate()
	if len(updatePlan.Changes.UpdateNew) != 1 {
		t.Fatalf("planner did not produce the expected update: %+v", updatePlan.Changes)
	}

	// Porkbun refuses the new target. The old answer and its owner must survive.
	const name, ownerName = "update-recover.example.com", "external-dns-cname.update-recover.example.com"
	wantPrimary, wantOwner := fake.contents(name), fake.contents(ownerName)
	fake.failEditContent.Store("new.example.net")
	err = registry.ApplyChanges(context.Background(), updatePlan.Changes)
	assertHeld(t, err, name)
	if got := fake.contents(name); !reflect.DeepEqual(got, wantPrimary) {
		t.Fatalf("a rejected target change altered the live record: got %v, want %v", got, wantPrimary)
	}
	if got := fake.contents(ownerName); !reflect.DeepEqual(got, wantOwner) {
		t.Fatalf("a rejected target change altered ownership: got %v, want %v", got, wantOwner)
	}

	// If the primary was removed by hand after the plan was made, the update has
	// to create it. When that fails there is nothing left to own, so the
	// ownership record must go too.
	fake.failEditContent.Store("")
	fake.mu.Lock()
	for id, record := range fake.records {
		if record.Name == name {
			delete(fake.records, id)
		}
	}
	fake.mu.Unlock()
	fake.failCreateType.Store("ALIAS")
	assertHeld(t, registry.ApplyChanges(context.Background(), updatePlan.Changes), name)
	assertFakeRecordTypes(t, fake, map[string]int{})
	current, err = registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 0 {
		t.Fatalf("registry returned an endpoint after failed replacement cleanup: %+v", current)
	}
}

func TestExternalDNSV023TXTRegistryOwnershipUpdateFailureLeavesPrimaryUntouched(t *testing.T) {
	fake := newFakePorkbun()
	fake.seed(
		porkbun.Record{ID: "primary", Name: "owner-update.example.com", Type: endpoint.RecordTypeA, Content: "192.0.2.1", TTL: "600"},
		porkbun.Record{ID: "owner", Name: "external-dns-a.owner-update.example.com", Type: endpoint.RecordTypeTXT, Content: "old-owner", TTL: "600"},
	)
	prov := newTestProvider(t, fake)

	primaryOld := endpoint.NewEndpoint("owner-update.example.com", endpoint.RecordTypeA, "192.0.2.1")
	primaryNew := endpoint.NewEndpoint("owner-update.example.com", endpoint.RecordTypeA, "192.0.2.2")
	ownershipOld := endpoint.NewEndpoint("external-dns-a.owner-update.example.com", endpoint.RecordTypeTXT, "old-owner")
	ownershipNew := endpoint.NewEndpoint("external-dns-a.owner-update.example.com", endpoint.RecordTypeTXT, "new-owner")
	ownershipOld.Labels[endpoint.OwnedRecordLabelKey] = primaryOld.DNSName
	ownershipNew.Labels[endpoint.OwnedRecordLabelKey] = primaryNew.DNSName

	fake.failEditContent.Store("new-owner")
	err := prov.ApplyChanges(context.Background(), &plan.Changes{
		UpdateOld: []*endpoint.Endpoint{primaryOld, ownershipOld},
		UpdateNew: []*endpoint.Endpoint{primaryNew, ownershipNew},
	})
	if err == nil {
		t.Fatal("forced ownership replacement failure unexpectedly succeeded")
	}
	fake.mu.Lock()
	primary := fake.records["primary"]
	owner := fake.records["owner"]
	fake.mu.Unlock()
	if primary.Content != "192.0.2.1" || owner.Content != "old-owner" {
		t.Fatalf("ownership failure mutated protected state: primary=%+v owner=%+v", primary, owner)
	}
}

// Two ownership values at one name are left by an update that got only half way.
// Both are ours, so the name stays owned, and the next cycle removes the old one.
func TestExternalDNSV023TXTRegistryMixedOwnershipUpdateIsFinishedByTheNextOne(t *testing.T) {
	fake := newFakePorkbun()
	fake.seed(
		porkbun.Record{ID: "primary", Name: "owner-repair.example.com", Type: endpoint.RecordTypeA, Content: "192.0.2.1", TTL: "600"},
		porkbun.Record{ID: "owner-old", Name: "external-dns-a.owner-repair.example.com", Type: endpoint.RecordTypeTXT, Content: "old-owner", TTL: "600"},
		porkbun.Record{ID: "owner-new", Name: "external-dns-a.owner-repair.example.com", Type: endpoint.RecordTypeTXT, Content: "new-owner", TTL: "600"},
	)
	prov := newTestProvider(t, fake)

	primaryOld := endpoint.NewEndpoint("owner-repair.example.com", endpoint.RecordTypeA, "192.0.2.1")
	primaryNew := endpoint.NewEndpoint("owner-repair.example.com", endpoint.RecordTypeA, "192.0.2.2")
	ownershipOld := endpoint.NewEndpoint("external-dns-a.owner-repair.example.com", endpoint.RecordTypeTXT, "old-owner")
	ownershipNew := endpoint.NewEndpoint("external-dns-a.owner-repair.example.com", endpoint.RecordTypeTXT, "new-owner")
	ownershipOld.Labels[endpoint.OwnedRecordLabelKey] = primaryOld.DNSName
	ownershipNew.Labels[endpoint.OwnedRecordLabelKey] = primaryNew.DNSName
	changes := &plan.Changes{
		UpdateOld: []*endpoint.Endpoint{primaryOld, ownershipOld},
		UpdateNew: []*endpoint.Endpoint{primaryNew, ownershipNew},
	}

	// Both values are there, so the update only has to remove the old one.
	fake.failDeleteContent.Store("old-owner")
	if err := prov.ApplyChanges(context.Background(), changes); err == nil {
		t.Fatal("forced mixed ownership repair failure unexpectedly succeeded")
	}
	if got := fake.contents(primaryNew.DNSName); !reflect.DeepEqual(got, []string{"A 192.0.2.1"}) {
		t.Fatalf("the address changed although its ownership update failed: %v", got)
	}

	fake.failDeleteContent.Store("")
	if _, err := prov.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := prov.ApplyChanges(context.Background(), changes); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := fake.contents(primaryNew.DNSName); !reflect.DeepEqual(got, []string{"A 192.0.2.2"}) {
		t.Fatalf("address after the retry = %v", got)
	}
	if got := fake.contents(ownershipNew.DNSName); !reflect.DeepEqual(got, []string{"TXT new-owner"}) {
		t.Fatalf("ownership after the retry = %v", got)
	}
}

func TestExternalDNSV023TXTRegistryCreateRecoveryCleansTypeSpecificOwnership(t *testing.T) {
	fake := newFakePorkbun()
	fake.seed(porkbun.Record{
		ID: "sibling", Name: "sibling.example.com", Type: endpoint.RecordTypeAAAA,
		Content: "2001:db8::1", TTL: "600",
	})
	prov := newTestProvider(t, fake)
	primary := endpoint.NewEndpoint("sibling.example.com", endpoint.RecordTypeA, "192.0.2.1")
	ownership := endpoint.NewEndpoint("external-dns-a.sibling.example.com", endpoint.RecordTypeTXT, "owner")
	ownership.Labels[endpoint.OwnedRecordLabelKey] = primary.DNSName
	changes := &plan.Changes{Create: []*endpoint.Endpoint{primary, ownership}}

	fake.failCreateType.Store(endpoint.RecordTypeA)
	if err := prov.ApplyChanges(context.Background(), changes); err == nil {
		t.Fatal("forced primary failure unexpectedly succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeAAAA: 1})

	// v0.23 always type-qualifies generated ownership names, so the AAAA sibling
	// must not preserve the failed A record's orphaned TXT marker.
	fake.failCreateType.Store("")
	if err := prov.ApplyChanges(context.Background(), changes); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{
		endpoint.RecordTypeA: 1, endpoint.RecordTypeAAAA: 1, endpoint.RecordTypeTXT: 1,
	})
}

func TestExternalDNSV023TXTRegistryCreateRecoveryCleansFailedSameNameTypeOwnership(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            "registry-same-name-recovery-test",
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	desired := []*endpoint.Endpoint{
		endpoint.NewEndpoint("dual-stack.example.com", endpoint.RecordTypeA, "192.0.2.1"),
		endpoint.NewEndpoint("dual-stack.example.com", endpoint.RecordTypeAAAA, "2001:db8::1"),
	}
	if _, err := registry.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.failCreateType.Store(endpoint.RecordTypeAAAA)
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: desired}); err == nil {
		t.Fatal("forced AAAA failure unexpectedly succeeded")
	}

	fake.mu.Lock()
	foundAOwner := false
	foundAAAAOwner := false
	for _, record := range fake.records {
		if record.Type != endpoint.RecordTypeTXT {
			continue
		}
		foundAOwner = foundAOwner || record.Name == "external-dns-a.dual-stack.example.com"
		foundAAAAOwner = foundAAAAOwner || record.Name == "external-dns-aaaa.dual-stack.example.com"
	}
	fake.mu.Unlock()
	if !foundAOwner || foundAAAAOwner {
		t.Fatalf("partial create left ownership markers: A=%t AAAA=%t", foundAOwner, foundAAAAOwner)
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 1})
	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatalf("registry could not read the recovered partial create: %v", err)
	}
	steadyDesired, err := singleAdjustedEndpoint(registry,
		endpoint.NewEndpoint("dual-stack.example.com", endpoint.RecordTypeA, "192.0.2.1"))
	if err != nil {
		t.Fatal(err)
	}
	steadyPlan := (&plan.Plan{
		Current: current, Desired: []*endpoint.Endpoint{steadyDesired},
		Policies:       []plan.Policy{&plan.UpsertOnlyPolicy{}},
		ManagedRecords: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA},
		OwnerID:        "registry-same-name-recovery-test",
	}).Calculate()
	if countPlanChanges(steadyPlan.Changes) != 0 {
		t.Fatalf("recovered A record did not converge without the failed AAAA: %+v", steadyPlan.Changes)
	}

	fake.failCreateType.Store("")
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Create: desired}); err != nil {
		t.Fatalf("retry after same-name partial create failed: %v", err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{
		endpoint.RecordTypeA: 1, endpoint.RecordTypeAAAA: 1, endpoint.RecordTypeTXT: 2,
	})
}

// seedStoredOwnership seeds an owned A record whose ownership TXT lists its
// labels out of canonical order, as an older writer or a serialization change
// leaves it. The labels parse identically, but re-serializing them yields a
// different value, so only the stored value matches the zone.
func seedStoredOwnership(t *testing.T, fake *fakePorkbun, name, ownerID string) string {
	t.Helper()
	resource := "ingress/default/" + strings.SplitN(name, ".", 2)[0]
	stored := "heritage=external-dns,external-dns/resource=" + resource + ",external-dns/owner=" + ownerID
	canonical := endpoint.Labels{endpoint.OwnerLabelKey: ownerID, endpoint.ResourceLabelKey: resource}.SerializePlain(false)
	if canonical == stored {
		t.Fatalf("fixture premise failed: stored ownership value is already canonical: %q", stored)
	}
	fake.seed(
		porkbun.Record{ID: "primary", Name: name, Type: endpoint.RecordTypeA, Content: "192.0.2.10", TTL: "600"},
		porkbun.Record{ID: "owner", Name: "external-dns-a." + name, Type: endpoint.RecordTypeTXT, Content: stored, TTL: "600"},
	)
	return canonical
}

// ExternalDNS v0.23 deletes an ownership TXT with the value Records read from
// the zone (kubernetes-sigs/external-dns#6680) instead of re-serializing its
// labels. The provider skips a delete whose value matches no record, so a
// regenerated value would leave this TXT behind silently.
func TestExternalDNSV023TXTRegistryDeletesStoredOwnershipValue(t *testing.T) {
	const ownerID = "registry-stored-delete-test"
	fake := newFakePorkbun()
	seedStoredOwnership(t, fake, "stored-delete.example.com", ownerID)
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            ownerID,
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 || current[0].Labels[endpoint.OwnerLabelKey] != ownerID {
		t.Fatalf("registry did not recognise the stored ownership: %+v", current)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

// Updates take the same stored-value path for the outgoing ownership TXT.
// The old record must be rewritten to the canonical value, not left beside a
// second ownership record for the same name.
func TestExternalDNSV023TXTRegistryUpdatesStoredOwnershipValue(t *testing.T) {
	const ownerID = "registry-stored-update-test"
	fake := newFakePorkbun()
	canonical := seedStoredOwnership(t, fake, "stored-update.example.com", ownerID)
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            ownerID,
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 {
		t.Fatalf("registry returned %d endpoints, want 1", len(current))
	}
	desired := endpoint.NewEndpoint("stored-update.example.com", endpoint.RecordTypeA, "192.0.2.11")
	desired.Labels[endpoint.ResourceLabelKey] = current[0].Labels[endpoint.ResourceLabelKey]
	desired, err = singleAdjustedEndpoint(registry, desired)
	if err != nil {
		t.Fatal(err)
	}
	updatePlan := (&plan.Plan{
		Current: current, Desired: []*endpoint.Endpoint{desired},
		Policies: []plan.Policy{&plan.SyncPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeA},
		OwnerID: ownerID,
	}).Calculate()
	if len(updatePlan.Changes.UpdateNew) != 1 {
		t.Fatalf("planner did not produce the expected update: %+v", updatePlan.Changes)
	}
	if err := registry.ApplyChanges(context.Background(), updatePlan.Changes); err != nil {
		t.Fatal(err)
	}

	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 1})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, record := range fake.records {
		switch record.Type {
		case endpoint.RecordTypeA:
			if record.Content != "192.0.2.11" {
				t.Fatalf("primary content = %q, want 192.0.2.11", record.Content)
			}
		case endpoint.RecordTypeTXT:
			if record.Content != canonical {
				t.Fatalf("ownership content = %q, want canonical %q", record.Content, canonical)
			}
		}
	}
}

// AdjustEndpoints keeps the source's case and final dot so the ExternalDNS
// client can re-attach its source objects. The planner and registry must still
// converge on the lowercase records Porkbun stores, ownership TXT included,
// rather than planning the same create on every cycle. Surrounding whitespace
// is trimmed, because the controller's domain filter would otherwise drop the
// endpoint from the plan, and policy sync would delete its record. A non-ASCII
// name that validates only because Go lowercases U+0130 to "i" is still
// canonicalized: ExternalDNS's IDNA mapping keeps it distinct from i.example.com.
func TestExternalDNSV023TXTRegistryConvergesSourceNameSpelling(t *testing.T) {
	const ownerID = "registry-name-spelling-test"
	tests := map[string]string{
		"App.Example.com":    "App.Example.com",
		"app.example.com.":   "app.example.com.",
		"app.example.com ":   "app.example.com",
		"App.Example.com. ":  "App.Example.com.",
		"\u0130.example.com": "i.example.com",
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakePorkbun()
			prov := newTestProvider(t, fake)
			registry, err := txtregistry.New(&externaldns.Config{
				TXTOwnerID:            ownerID,
				TXTPrefix:             "external-dns-%{record_type}.",
				ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
			}, upstreamProviderAdapter{provider: prov})
			if err != nil {
				t.Fatal(err)
			}

			for cycle := range 2 {
				current, err := registry.Records(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				desired, err := singleAdjustedEndpoint(registry, &endpoint.Endpoint{
					DNSName: name, RecordType: endpoint.RecordTypeA, Targets: endpoint.Targets{"192.0.2.10"},
					Labels: endpoint.Labels{endpoint.ResourceLabelKey: "service/default/app"},
				})
				if err != nil {
					t.Fatal(err)
				}
				if desired.DNSName != want {
					t.Fatalf("AdjustEndpoints turned %q into %q, want %q", name, desired.DNSName, want)
				}
				// The controller narrows the plan with its own and the webhook's
				// domain filters.
				calculated := (&plan.Plan{
					Current: current, Desired: []*endpoint.Endpoint{desired},
					Policies: []plan.Policy{&plan.SyncPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeA},
					DomainFilter: endpoint.MatchAllDomainFilters{endpoint.NewDomainFilter([]string{"example.com"}), prov.GetDomainFilter()},
					OwnerID:      ownerID,
				}).Calculate()
				if cycle == 1 {
					if countPlanChanges(calculated.Changes) != 0 || len(calculated.Planned) != 1 {
						t.Fatalf("second cycle did not converge: planned=%d changes=%+v", len(calculated.Planned), calculated.Changes)
					}
					break
				}
				if len(calculated.Changes.Create) != 1 || countPlanChanges(calculated.Changes) != 1 {
					t.Fatalf("first cycle planned %+v, want one create", calculated.Changes)
				}
				if err := registry.ApplyChanges(context.Background(), calculated.Changes); err != nil {
					t.Fatal(err)
				}
			}

			assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 1})
			fake.mu.Lock()
			defer fake.mu.Unlock()
			stored := canonicalDNSName(want)
			for _, record := range fake.records {
				if record.Name != stored && record.Name != "external-dns-a."+stored {
					t.Fatalf("stored record name %q, want %q without a final dot", record.Name, stored)
				}
			}
		})
	}
}

// The TXT registry looks up existing ownership markers with the desired
// endpoint's spelling, so for App.Example.com it misses a stored lowercase
// orphan and requests a marker anyway. When the orphan holds exactly the value
// the registry generates, which is what this controller version writes, the
// provider finds that record and writes nothing new. A marker serialized
// differently is duplicated instead; the changelog documents that residual.
func TestExternalDNSV023TXTRegistryReusesIdenticalOrphanForSourceNameSpelling(t *testing.T) {
	const ownerID = "registry-orphan-spelling-test"
	stored := endpoint.Labels{endpoint.OwnerLabelKey: ownerID, endpoint.ResourceLabelKey: "service/default/app"}.SerializePlain(false)
	fake := newFakePorkbun()
	fake.seed(porkbun.Record{ID: "orphan", Name: "external-dns-a.app.example.com", Type: endpoint.RecordTypeTXT, Content: stored, TTL: "600"})
	prov := newTestProvider(t, fake)
	registry, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID:            ownerID,
		TXTPrefix:             "external-dns-%{record_type}.",
		ManagedDNSRecordTypes: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}, upstreamProviderAdapter{provider: prov})
	if err != nil {
		t.Fatal(err)
	}

	current, err := registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	desired, err := singleAdjustedEndpoint(registry, &endpoint.Endpoint{
		DNSName: "App.Example.com", RecordType: endpoint.RecordTypeA, Targets: endpoint.Targets{"192.0.2.10"},
		Labels: endpoint.Labels{endpoint.ResourceLabelKey: "service/default/app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	created := (&plan.Plan{
		Current: current, Desired: []*endpoint.Endpoint{desired},
		Policies: []plan.Policy{&plan.SyncPolicy{}}, ManagedRecords: []string{endpoint.RecordTypeA},
		OwnerID: ownerID,
	}).Calculate()
	if err := registry.ApplyChanges(context.Background(), created.Changes); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{endpoint.RecordTypeA: 1, endpoint.RecordTypeTXT: 1})

	current, err = registry.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 1 || current[0].Labels[endpoint.OwnerLabelKey] != ownerID {
		t.Fatalf("registry did not read the reused ownership: %+v", current)
	}
	if err := registry.ApplyChanges(context.Background(), &plan.Changes{Delete: current}); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

func assertFakeRecordTypes(t *testing.T, fake *fakePorkbun, want map[string]int) {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	got := make(map[string]int)
	for _, record := range fake.records {
		got[record.Type]++
	}
	if len(got) != len(want) {
		t.Fatalf("record type counts = %v, want %v", got, want)
	}
	for recordType, count := range want {
		if got[recordType] != count {
			t.Fatalf("record type counts = %v, want %v", got, want)
		}
	}
}
