package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/pkg/apis/externaldns"
	"sigs.k8s.io/external-dns/plan"
	externalprovider "sigs.k8s.io/external-dns/provider"
	"sigs.k8s.io/external-dns/registry"
	txtregistry "sigs.k8s.io/external-dns/registry/txt"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

const isolationOwner = "isolation-test"

func newTXTRegistry(t *testing.T, prov externalprovider.Provider, options ...func(*externaldns.Config)) registry.Registry {
	t.Helper()
	cfg := &externaldns.Config{
		TXTOwnerID:             isolationOwner,
		TXTPrefix:              "external-dns-%{record_type}.",
		TXTWildcardReplacement: "_wildcard",
		ManagedDNSRecordTypes:  []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
	}
	for _, option := range options {
		option(cfg)
	}
	reg, err := txtregistry.New(cfg, prov)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// reconcile runs one ExternalDNS cycle with the real registry and planner
// under policy=sync, the policy that deletes what is no longer desired.
func reconcile(t *testing.T, reg registry.Registry, desired ...*endpoint.Endpoint) error {
	t.Helper()
	changes := planCycle(t, reg, desired...)
	if !changes.HasChanges() {
		return nil
	}
	return reg.ApplyChanges(context.Background(), changes)
}

// planCycle runs the first half of a cycle, up to the changes to apply.
func planCycle(t *testing.T, reg registry.Registry, desired ...*endpoint.Endpoint) *plan.Changes {
	t.Helper()
	current, err := reg.Records(context.Background())
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	adjusted, err := reg.AdjustEndpoints(copyEndpoints(desired))
	if err != nil {
		t.Fatalf("AdjustEndpoints: %v", err)
	}
	return (&plan.Plan{
		Current: current, Desired: adjusted,
		Policies:       []plan.Policy{&plan.SyncPolicy{}},
		ManagedRecords: []string{endpoint.RecordTypeA, endpoint.RecordTypeAAAA, endpoint.RecordTypeCNAME},
		DomainFilter:   endpoint.MatchAllDomainFilters{reg.GetDomainFilter()},
		OwnerID:        isolationOwner,
	}).Calculate().Changes
}

// One bad Ingress must cost only its own name. With policy=sync the danger is
// not just a missed update: the planner can answer a bad desired endpoint by
// deleting the record that is live today.
func TestInvalidDesiredEndpointLeavesLiveRecordAndOtherNamesAlone(t *testing.T) {
	const live = "live.example.com"
	good := endpoint.NewEndpoint(live, endpoint.RecordTypeA, "192.0.2.1")
	cases := map[string]*endpoint.Endpoint{
		"invalid address": endpoint.NewEndpoint(live, endpoint.RecordTypeA, "192.0.2.1", "not-an-ip"),
		"negative TTL":    endpoint.NewEndpointWithTTL(live, endpoint.RecordTypeA, -1, "192.0.2.2"),
		// The planner keys endpoints by name and set identifier, so this one
		// arrives as a create plus a delete of the live record.
		"set identifier": endpoint.NewEndpoint(live, endpoint.RecordTypeA, "192.0.2.2").WithSetIdentifier("weighted"),
		// So does a change of record type.
		"two CNAME targets": endpoint.NewEndpoint(live, endpoint.RecordTypeCNAME, "one.example.net", "two.example.net"),
		"invalid CNAME":     endpoint.NewEndpoint(live, endpoint.RecordTypeCNAME, "bad target.example.net"),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakePorkbun()
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
			if err := reconcile(t, reg, good, endpoint.NewEndpoint("old.example.com", endpoint.RecordTypeA, "192.0.2.3")); err != nil {
				t.Fatal(err)
			}
			wantLive := fake.contents(live)
			wantOwner := fake.contents("external-dns-a." + live)
			if len(wantLive) != 1 || len(wantOwner) != 1 {
				t.Fatalf("setup left live=%v owner=%v", wantLive, wantOwner)
			}

			// In one cycle: the bad change, a new name and a name to delete.
			added := endpoint.NewEndpoint("new.example.com", endpoint.RecordTypeA, "192.0.2.4")
			assertHeld(t, reconcile(t, reg, bad, added), live)

			if got := fake.contents(live); !reflect.DeepEqual(got, wantLive) {
				t.Errorf("live record = %v, want it untouched as %v", got, wantLive)
			}
			if got := fake.contents("external-dns-a." + live); !reflect.DeepEqual(got, wantOwner) {
				t.Errorf("ownership = %v, want it untouched as %v", got, wantOwner)
			}
			if got := fake.contents("new.example.com"); !reflect.DeepEqual(got, []string{"A 192.0.2.4"}) {
				t.Errorf("new name = %v, want it created in the same cycle", got)
			}
			if got := fake.contents("old.example.com"); len(got) != 0 {
				t.Errorf("removed name = %v, want it deleted in the same cycle", got)
			}

			// It stays held, without rewriting anything, until it is fixed.
			fake.mu.Lock()
			before := len(fake.writes)
			fake.mu.Unlock()
			assertHeld(t, reconcile(t, reg, bad, added), live)
			fake.mu.Lock()
			after := append([]string(nil), fake.writes...)
			fake.mu.Unlock()
			if len(after) != before {
				t.Errorf("a held name caused writes on the next cycle: %v", after[before:])
			}
			if err := reconcile(t, reg, endpoint.NewEndpoint(live, endpoint.RecordTypeA, "192.0.2.5"), added); err != nil {
				t.Fatalf("fixing the endpoint did not release the name: %v", err)
			}
			if got := fake.contents(live); !reflect.DeepEqual(got, []string{"A 192.0.2.5"}) {
				t.Errorf("released name = %v", got)
			}
		})
	}
}

func TestMaxDeletesStopsAMassRemovalButNothingElse(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake, func(cfg *Config) { cfg.MaxDeletes = 2 })
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov})
	address := func(name string) *endpoint.Endpoint {
		return endpoint.NewEndpoint(name+".example.com", endpoint.RecordTypeA, "192.0.2.1")
	}
	if err := reconcile(t, reg, address("a"), address("b"), address("c"), address("d")); err != nil {
		t.Fatal(err)
	}

	// The sources suddenly forget three names, change one's type and add one.
	retyped := endpoint.NewEndpoint("d.example.com", endpoint.RecordTypeCNAME, "lb.example.net")
	err := reconcile(t, reg, retyped, address("e"))
	assertHeld(t, err, "a.example.com", "b.example.com", "c.example.com")
	for name, want := range map[string]string{
		"a": "A 192.0.2.1", "b": "A 192.0.2.1", "c": "A 192.0.2.1", "d": "CNAME lb.example.net", "e": "A 192.0.2.1",
	} {
		if got := fake.contents(name + ".example.com"); !reflect.DeepEqual(got, []string{want}) {
			t.Errorf("%s = %v, want %s", name, got, want)
		}
	}

	// Two removals are within the limit.
	if err := reconcile(t, reg, address("a"), retyped, address("e")); err != nil {
		t.Fatalf("removals within the limit were held: %v", err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{"A": 2, "CNAME": 1, "TXT": 3})
}

// ExternalDNS drops a desired endpoint whose name its domain filter does not
// match or whose type it does not manage. If that endpoint is also one the
// webhook could not represent, the plan contains nothing but the deletion of the
// live record, and the promise to leave the name alone has to cover that too.
func TestRejectedEndpointIsNeverAnsweredWithADelete(t *testing.T) {
	twoTargets := []string{"one.example.net", "two.example.net"}
	for name, tt := range map[string]struct {
		live string
		bad  *endpoint.Endpoint
	}{
		"trailing space":   {"app.example.com", endpoint.NewEndpoint("app.example.com ", endpoint.RecordTypeCNAME, twoTargets...)},
		"leading space":    {"app.example.com", endpoint.NewEndpoint(" app.example.com", endpoint.RecordTypeCNAME, twoTargets...)},
		"lowercase type":   {"app.example.com", &endpoint.Endpoint{DNSName: "app.example.com", RecordType: "cname", Targets: twoTargets}},
		"padded type":      {"app.example.com", &endpoint.Endpoint{DNSName: "app.example.com", RecordType: "CNAME ", Targets: twoTargets}},
		"type ALIAS":       {"app.example.com", &endpoint.Endpoint{DNSName: "app.example.com", RecordType: "ALIAS", Targets: []string{"new.example.net"}}},
		"Unicode name":     {"xn--bcher-kva.example.com", endpoint.NewEndpoint("bücher.example.com", endpoint.RecordTypeCNAME, "new.example.net")},
		"folded to ASCII":  {"i.example.com", endpoint.NewEndpoint("\u0130.example.com", endpoint.RecordTypeCNAME, twoTargets...)},
		"final dot, upper": {"app.example.com", endpoint.NewEndpoint("App.Example.com.", endpoint.RecordTypeCNAME, twoTargets...)},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakePorkbun()
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
			if err := reconcile(t, reg, endpoint.NewEndpoint(tt.live, endpoint.RecordTypeCNAME, "live.example.net")); err != nil {
				t.Fatal(err)
			}
			fake.writes = nil
			err := reconcile(t, reg, tt.bad)
			var held *HeldError
			if !errors.As(err, &held) {
				t.Errorf("error = %v, want the name reported as held", err)
			}
			if len(fake.writes) != 0 {
				t.Errorf("the live record was touched: %v", fake.writes)
			}

			// Once the bad endpoint is really gone, the record may go as well.
			if err := reconcile(t, reg); err != nil {
				t.Fatal(err)
			}
			if got := fake.contents(tt.live); len(got) != 0 {
				t.Errorf("record outlived its source: %v", got)
			}
		})
	}
}

// Types ExternalDNS knows but does not manage by default reach the webhook too.
// The planner ignores them, so they must not get in the way of the name.
func TestUnmanagedTypeDoesNotHoldItsName(t *testing.T) {
	fake := newFakePorkbun()
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
	pointer := &endpoint.Endpoint{DNSName: "app.example.com", RecordType: "NAPTR", Targets: []string{"whatever"}}
	for _, address := range []string{"192.0.2.1", "192.0.2.2"} {
		if err := reconcile(t, reg, endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeA, address), pointer); err != nil {
			t.Fatal(err)
		}
		if got := fake.contents("app.example.com"); !reflect.DeepEqual(got, []string{"A " + address}) {
			t.Fatalf("records = %v, want %s", got, address)
		}
	}
}

// Porkbun can refuse one record for reasons no local check knows about.
func TestRejectedRecordDoesNotBlockTheRestOfTheBatch(t *testing.T) {
	fake := newFakePorkbun()
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
	fake.failStatus.Store(http.StatusBadRequest)
	fake.failCreateContent.Store("192.0.2.66")

	desired := []*endpoint.Endpoint{endpoint.NewEndpoint("bad.example.com", endpoint.RecordTypeA, "192.0.2.66")}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		desired = append(desired, endpoint.NewEndpoint(name+".example.com", endpoint.RecordTypeA, "192.0.2.1"))
	}
	assertHeld(t, reconcile(t, reg, desired...), "bad.example.com")

	for _, ep := range desired[1:] {
		if got := fake.contents(ep.DNSName); !reflect.DeepEqual(got, []string{"A 192.0.2.1"}) {
			t.Errorf("%s = %v, want it created despite the rejected name", ep.DNSName, got)
		}
		if got := fake.contents("external-dns-a." + ep.DNSName); len(got) != 1 {
			t.Errorf("%s has %d ownership records, want 1", ep.DNSName, len(got))
		}
	}
	if got := fake.contents("external-dns-a.bad.example.com"); len(got) != 0 {
		t.Errorf("rejected name kept an ownership record for nothing: %v", got)
	}
}

// Failures that every later name would meet as well must stop the batch, or a
// large one would spend its whole deadline repeating them.
func TestBatchWideFailureStopsTheBatch(t *testing.T) {
	for name, status := range map[string]int{
		"overloaded":          http.StatusServiceUnavailable,
		"rate limited":        http.StatusTooManyRequests,
		"credentials refused": http.StatusForbidden,
		"unauthorized":        http.StatusUnauthorized,
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakePorkbun()
			prov := newTestProvider(t, fake)
			fake.failStatus.Store(int32(status))
			fake.failCreate.Store(true)
			writes := 0
			fake.interceptWrite = func() int { writes++; return 0 }
			err := applyAfterRead(prov, &plan.Changes{Create: []*endpoint.Endpoint{
				{DNSName: "one.example.com", RecordType: "A", Targets: []string{"192.0.2.1"}},
				{DNSName: "two.example.com", RecordType: "A", Targets: []string{"192.0.2.2"}},
				{DNSName: "three.example.com", RecordType: "A", Targets: []string{"192.0.2.3"}},
			}})
			var apiErr *porkbun.APIError
			if !errors.As(err, &apiErr) || apiErr.HTTPStatus != status {
				t.Fatalf("error = %v, want the HTTP %d from Porkbun", err, status)
			}
			var held *HeldError
			if errors.As(err, &held) {
				t.Fatalf("a batch-wide failure was reported as held names: %v", err)
			}
			if writes != 1 {
				t.Fatalf("attempted %d writes, want only the first", writes)
			}
		})
	}
}

// writeBudget cancels a context once a number of writes have been answered, as
// when a deadline expires while the webhook waits for its next request slot.
type writeBudget struct {
	left   int
	cancel context.CancelFunc
}

func (b *writeBudget) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || strings.HasPrefix(req.URL.Path, "/dns/retrieve/") {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if b.left--; b.left == 0 {
		b.cancel()
	}
	return resp, err
}

// budgetedProvider returns a provider whose writes run through a writeBudget.
func budgetedProvider(t *testing.T, fake *fakePorkbun) (*Provider, *writeBudget) {
	t.Helper()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	budget := &writeBudget{cancel: func() {}}
	prov := newTestProvider(t, fake)
	prov.client = porkbun.New("k", "s",
		porkbun.WithBaseURL(srv.URL), porkbun.WithMinGap(0), porkbun.WithMaxRetries(0),
		porkbun.WithHTTPClient(&http.Client{Transport: budget}))
	return prov, budget
}

// ExternalDNS gives up on a request after its deadline, and both containers stop
// together. Later names must not be attempted then, but the name in progress has
// to be finished: what is left to do is only remembered in memory.
func TestCanceledBatchFinishesTheNameItStarted(t *testing.T) {
	address := func(name string) *endpoint.Endpoint {
		return endpoint.NewEndpoint(name+".example.com", endpoint.RecordTypeA, "192.0.2.1")
	}
	for _, tt := range []struct {
		title  string
		before []*endpoint.Endpoint
		writes int // answered before the context ends
		want   map[string]int
	}{
		// The first write removes an address; its ownership record must follow.
		{"delete", []*endpoint.Endpoint{address("a"), address("b"), address("c")}, 1, map[string]int{"A": 2, "TXT": 2}},
		// The first write creates an ownership record; its address must follow.
		{"create", nil, 1, map[string]int{"A": 1, "TXT": 1}},
	} {
		t.Run(tt.title, func(t *testing.T) {
			fake := newFakePorkbun()
			prov, budget := budgetedProvider(t, fake)
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov})
			if err := reconcile(t, reg, tt.before...); err != nil {
				t.Fatal(err)
			}
			current, err := reg.Records(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			changes := &plan.Changes{Delete: current}
			if tt.before == nil {
				changes = &plan.Changes{Create: []*endpoint.Endpoint{address("a"), address("b")}}
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			budget.left, budget.cancel = tt.writes, cancel
			err = reg.ApplyChanges(ctx, changes)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want the cancellation", err)
			}
			var held *HeldError
			if errors.As(err, &held) {
				t.Fatalf("a canceled batch was reported as held names: %v", err)
			}
			assertFakeRecordTypes(t, fake, tt.want)
		})
	}
}

// Porkbun can finish a create after the client has given up on it. Rolling back
// the ownership record in the meantime would leave that record without an owner,
// and ExternalDNS would never update or delete it.
func TestLateCreateKeepsItsOwner(t *testing.T) {
	const name, ownerName = "slow.example.com", "external-dns-a.slow.example.com"
	address := func(target string) *endpoint.Endpoint {
		return endpoint.NewEndpoint(name, endpoint.RecordTypeA, target)
	}
	unanswered := func(t *testing.T) (*fakePorkbun, *Provider, registry.Registry) {
		fake := newFakePorkbun()
		prov := newTestProvider(t, fake)
		reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov})
		fake.failStatus.Store(http.StatusServiceUnavailable)
		fake.failCreateContent.Store("192.0.2.1")
		if err := reconcile(t, reg, address("192.0.2.1")); err == nil {
			t.Fatal("unanswered create succeeded")
		}
		if got := fake.contents(ownerName); len(got) != 1 {
			t.Fatalf("ownership = %v, want it kept while the create may still land", got)
		}
		fake.failCreateContent.Store("")
		return fake, prov, reg
	}

	t.Run("lands", func(t *testing.T) {
		fake, _, reg := unanswered(t)
		fake.seed(porkbun.Record{Name: name, Type: "A", Content: "192.0.2.1", TTL: "600"})
		if err := reconcile(t, reg, address("192.0.2.2")); err != nil {
			t.Fatal(err)
		}
		if got := fake.contents(name); !reflect.DeepEqual(got, []string{"A 192.0.2.2"}) {
			t.Fatalf("late record = %v, want it owned and updated", got)
		}
		if err := reconcile(t, reg); err != nil {
			t.Fatal(err)
		}
		assertFakeRecordTypes(t, fake, map[string]int{})
	})

	t.Run("never lands", func(t *testing.T) {
		fake, prov, reg := unanswered(t)
		// The source is gone too, so nothing recreates the record.
		if err := reconcile(t, reg); err != nil {
			t.Fatal(err)
		}
		if got := fake.contents(ownerName); len(got) != 1 {
			t.Fatalf("ownership = %v, want it kept until the create has had time to land", got)
		}
		prov.stopWaiting()
		if err := reconcile(t, reg); err != nil {
			t.Fatal(err)
		}
		assertFakeRecordTypes(t, fake, map[string]int{})
	})
}

// A first sync can need more writes than one request has time for. Every cycle
// must then publish some names for good. Writing all ownership records first
// used to spend the whole deadline on them, remove them again on the next cycle
// and start over, forever.
func TestDeadlineShorterThanTheBatchStillMakesProgress(t *testing.T) {
	const names, writesPerCycle = 9, 5
	fake := newFakePorkbun()
	prov, budget := budgetedProvider(t, fake)
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov})
	var desired []*endpoint.Endpoint
	for i := range names {
		desired = append(desired, endpoint.NewEndpoint(intToString(int64(i))+".example.com", endpoint.RecordTypeA, "192.0.2.1"))
	}

	published := 0
	for cycle := 1; published < names; cycle++ {
		if cycle > names {
			t.Fatalf("still only %d of %d names after %d cycles", published, names, cycle-1)
		}
		current, err := reg.Records(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		adjusted, err := reg.AdjustEndpoints(copyEndpoints(desired))
		if err != nil {
			t.Fatal(err)
		}
		changes := (&plan.Plan{
			Current: current, Desired: adjusted, Policies: []plan.Policy{&plan.SyncPolicy{}},
			ManagedRecords: []string{endpoint.RecordTypeA}, OwnerID: isolationOwner,
		}).Calculate().Changes

		ctx, cancel := context.WithCancel(context.Background())
		budget.left, budget.cancel = writesPerCycle, cancel
		err = reg.ApplyChanges(ctx, changes)
		cancel()

		now, owners := 0, 0
		for _, r := range fake.records {
			if r.Type == endpoint.RecordTypeA {
				now++
			} else {
				owners++
			}
		}
		if now <= published {
			t.Fatalf("cycle %d made no progress: %d names published, was %d (error: %v)", cycle, now, published, err)
		}
		if owners != now {
			t.Fatalf("cycle %d left %d ownership records for %d names", cycle, owners, now)
		}
		published = now
	}
}

func TestRejectsOneNameGoesByErrorCode(t *testing.T) {
	api := func(status int, code string) error {
		return fmt.Errorf("create: %w", &porkbun.APIError{HTTPStatus: status, Code: code})
	}
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{api(400, "RECORD_CONFLICT"), true},
		{api(400, "ZONE_RECORD_LIMIT"), true}, // deletes and updates still work
		{api(403, "LOGIN_EMAIL_PROTECTED"), true},
		{api(200, ""), true},
		{validationErrorf("bad target"), true},
		{api(403, "INSUFFICIENT_SCOPE"), false},
		{api(403, "SOMETHING_NEW"), false},
		{api(400, "INVALID_API_KEYS_001"), false},
		{api(400, "API_ACCESS_DISABLED"), false},
		{api(500, "DNS_READ_FAILED"), false},
		{&porkbun.APIError{HTTPStatus: 429, Retryable: true}, false},
		{context.DeadlineExceeded, false},
		{errors.Join(api(400, "RECORD_CONFLICT"), context.Canceled), false},
		{errors.New("connection reset"), false},
	} {
		if got := rejectsOneName(tt.err); got != tt.want {
			t.Errorf("rejectsOneName(%v) = %t, want %t", tt.err, got, tt.want)
		}
	}
}

// Resolvers cache a missing name for as long as the zone's SOA allows, so a
// target change must never pass through a state in which the name has no record.
func TestTargetChangeNeverLeavesNameWithoutRecord(t *testing.T) {
	const name = "steady.example.com"
	for _, tt := range []struct {
		title      string
		recordType string
		alias      bool
		from, to   []string
		wantWrites []string
	}{
		{"one address", "A", false, []string{"192.0.2.1"}, []string{"192.0.2.2"}, []string{"edit " + name + " A 192.0.2.2"}},
		{"one CNAME", "CNAME", false, []string{"old.example.net"}, []string{"new.example.net"}, []string{"edit " + name + " CNAME new.example.net"}},
		{"one ALIAS", "CNAME", true, []string{"old.example.net"}, []string{"new.example.net"}, []string{"edit " + name + " ALIAS new.example.net"}},
		{
			"node replaced in a round robin", "A", false,
			[]string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}, []string{"192.0.2.2", "192.0.2.3", "192.0.2.4"},
			[]string{"edit " + name + " A 192.0.2.4"},
		},
		{
			"growing", "A", false, []string{"192.0.2.1"}, []string{"192.0.2.2", "192.0.2.3"},
			[]string{"edit " + name + " A 192.0.2.2", "create " + name + " A 192.0.2.3"},
		},
		{
			"shrinking", "A", false, []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}, []string{"192.0.2.4"},
			[]string{"edit " + name + " A 192.0.2.4", "delete " + name + " A 192.0.2.2", "delete " + name + " A 192.0.2.3"},
		},
		{
			"target removed", "A", false, []string{"192.0.2.1", "192.0.2.2"}, []string{"192.0.2.2"},
			[]string{"delete " + name + " A 192.0.2.1"},
		},
	} {
		t.Run(tt.title, func(t *testing.T) {
			fake := newFakePorkbun()
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
			desired := func(targets []string) *endpoint.Endpoint {
				ep := endpoint.NewEndpoint(name, tt.recordType, targets...)
				if tt.alias {
					ep.SetProviderSpecificProperty(providerSpecificAlias, "true")
				}
				return ep
			}
			if err := reconcile(t, reg, desired(tt.from)); err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.writes = nil
			fake.afterMutation = func(records map[string]porkbun.Record) {
				for _, r := range records {
					if r.Name == name {
						return
					}
				}
				t.Error("the name had no record in the middle of the change")
			}
			fake.mu.Unlock()

			if err := reconcile(t, reg, desired(tt.to)); err != nil {
				t.Fatal(err)
			}
			got := fake.writesFor(name)
			sort.Strings(got)
			want := append([]string(nil), tt.wantWrites...)
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("writes = %v, want %v", got, want)
			}
			if err := reconcile(t, reg, desired(tt.to)); err != nil {
				t.Fatal(err)
			}
			if again := fake.writesFor(name); len(again) != len(got) {
				t.Errorf("the change did not converge; a second cycle wrote %v", again[len(got):])
			}
		})
	}
}

// Moving a name from an address to a hostname, or back, changes its record type.
func TestTypeChangeNeverLeavesNameWithoutRecord(t *testing.T) {
	const name = "moved.example.com"
	address := func(targets ...string) *endpoint.Endpoint {
		return endpoint.NewEndpoint(name, endpoint.RecordTypeA, targets...)
	}
	v6 := endpoint.NewEndpoint(name, endpoint.RecordTypeAAAA, "2001:db8::1")
	cname := endpoint.NewEndpoint(name, endpoint.RecordTypeCNAME, "lb.example.net")
	alias := cname.DeepCopy()
	alias.SetProviderSpecificProperty(providerSpecificAlias, "true")

	for _, tt := range []struct {
		title     string
		from, to  []*endpoint.Endpoint
		want      []string
		wantOwner []string // record types with an ownership record afterwards
	}{
		{"address to CNAME", []*endpoint.Endpoint{address("192.0.2.1")}, []*endpoint.Endpoint{cname}, []string{"CNAME lb.example.net"}, []string{"cname"}},
		{"round robin to CNAME", []*endpoint.Endpoint{address("192.0.2.1", "192.0.2.2", "192.0.2.3")}, []*endpoint.Endpoint{cname}, []string{"CNAME lb.example.net"}, []string{"cname"}},
		{"dual stack to CNAME", []*endpoint.Endpoint{address("192.0.2.1"), v6}, []*endpoint.Endpoint{cname}, []string{"CNAME lb.example.net"}, []string{"cname"}},
		{"address to ALIAS", []*endpoint.Endpoint{address("192.0.2.1", "192.0.2.2")}, []*endpoint.Endpoint{alias}, []string{"ALIAS lb.example.net"}, []string{"cname"}},
		{"one address to ALIAS", []*endpoint.Endpoint{address("192.0.2.1")}, []*endpoint.Endpoint{alias}, []string{"ALIAS lb.example.net"}, []string{"cname"}},
		{"dual stack to ALIAS", []*endpoint.Endpoint{address("192.0.2.1", "192.0.2.2"), v6}, []*endpoint.Endpoint{alias}, []string{"ALIAS lb.example.net"}, []string{"cname"}},
		{"ALIAS to dual stack", []*endpoint.Endpoint{alias}, []*endpoint.Endpoint{address("192.0.2.1", "192.0.2.2"), v6}, []string{"A 192.0.2.1", "A 192.0.2.2", "AAAA 2001:db8::1"}, []string{"a", "aaaa"}},
		{"CNAME to address", []*endpoint.Endpoint{cname}, []*endpoint.Endpoint{address("192.0.2.1")}, []string{"A 192.0.2.1"}, []string{"a"}},
		{"CNAME to dual stack", []*endpoint.Endpoint{cname}, []*endpoint.Endpoint{address("192.0.2.1", "192.0.2.2"), v6}, []string{"A 192.0.2.1", "A 192.0.2.2", "AAAA 2001:db8::1"}, []string{"a", "aaaa"}},
		{"IPv4 to IPv6", []*endpoint.Endpoint{address("192.0.2.1")}, []*endpoint.Endpoint{v6}, []string{"AAAA 2001:db8::1"}, []string{"aaaa"}},
	} {
		t.Run(tt.title, func(t *testing.T) {
			fake := newFakePorkbun()
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
			if err := reconcile(t, reg, tt.from...); err != nil {
				t.Fatal(err)
			}
			fake.afterMutation = func(records map[string]porkbun.Record) {
				for _, r := range records {
					if r.Name == name {
						return
					}
				}
				t.Error("the name had no record in the middle of the change")
			}
			if err := reconcile(t, reg, tt.to...); err != nil {
				t.Fatal(err)
			}
			if got := fake.contents(name); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("records = %v, want %v", got, tt.want)
			}
			var owners []string
			for _, recordType := range []string{"a", "aaaa", "cname"} {
				if len(fake.contents("external-dns-"+recordType+"."+name)) > 0 {
					owners = append(owners, recordType)
				}
			}
			if !reflect.DeepEqual(owners, tt.wantOwner) {
				t.Errorf("ownership records for %v, want %v", owners, tt.wantOwner)
			}
			writes := len(fake.writes)
			if err := reconcile(t, reg, tt.to...); err != nil || len(fake.writes) != writes {
				t.Errorf("did not converge: err=%v, extra writes=%v", err, fake.writes[writes:])
			}
		})
	}

	t.Run("refused by Porkbun", func(t *testing.T) {
		fake := newFakePorkbun()
		reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
		if err := reconcile(t, reg, address("192.0.2.1")); err != nil {
			t.Fatal(err)
		}
		before := fake.contents(name)
		fake.failEditContent.Store("lb.example.net")
		assertHeld(t, reconcile(t, reg, cname), name)
		if got := fake.contents(name); !reflect.DeepEqual(got, before) {
			t.Errorf("records = %v, want the old answer kept as %v", got, before)
		}
		if a, c := fake.contents("external-dns-a."+name), fake.contents("external-dns-cname."+name); len(a) != 1 || len(c) != 0 {
			t.Errorf("ownership: a=%v cname=%v, want only the old one", a, c)
		}
	})

	t.Run("blocked by another record", func(t *testing.T) {
		fake := newFakePorkbun()
		reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
		if err := reconcile(t, reg, address("192.0.2.1", "192.0.2.2")); err != nil {
			t.Fatal(err)
		}
		fake.seed(porkbun.Record{Name: name, Type: "TXT", Content: "added by hand", TTL: "600"})
		before := fake.contents(name)
		assertHeld(t, reconcile(t, reg, cname), name)
		if got := fake.contents(name); !reflect.DeepEqual(got, before) {
			t.Errorf("records = %v, want all of them kept as %v", got, before)
		}
	})
}

// ExternalDNS lists a name's record types in no particular order. Whatever it is,
// clients that only have IPv4 must get an answer at every moment.
func TestTypeChangeKeepsIPv4Answered(t *testing.T) {
	const name = "moved.example.com"
	v4 := endpoint.NewEndpoint(name, endpoint.RecordTypeA, "192.0.2.1")
	v6 := endpoint.NewEndpoint(name, endpoint.RecordTypeAAAA, "2001:db8::1")
	text := endpoint.NewEndpoint(name, endpoint.RecordTypeTXT, "text")
	cname := endpoint.NewEndpoint(name, endpoint.RecordTypeCNAME, "lb.example.net")
	alias := cname.DeepCopy()
	alias.SetProviderSpecificProperty(providerSpecificAlias, "true")
	for _, tt := range []struct{ from, to []*endpoint.Endpoint }{
		{[]*endpoint.Endpoint{v4, v6, text}, []*endpoint.Endpoint{alias}},
		{[]*endpoint.Endpoint{v4, v6}, []*endpoint.Endpoint{text, alias}},
		{[]*endpoint.Endpoint{text, alias}, []*endpoint.Endpoint{v6, v4}},
		{[]*endpoint.Endpoint{alias}, []*endpoint.Endpoint{text, v4}},
		{[]*endpoint.Endpoint{cname}, []*endpoint.Endpoint{v4, v6, text}},
		{[]*endpoint.Endpoint{cname}, []*endpoint.Endpoint{text, v6, v4}},
		{[]*endpoint.Endpoint{v4, v6, text}, []*endpoint.Endpoint{cname}},
		{[]*endpoint.Endpoint{text, v6, v4}, []*endpoint.Endpoint{cname}},
	} {
		fake := newFakePorkbun()
		prov := newTestProvider(t, fake)
		if err := applyAfterRead(prov, &plan.Changes{Create: copyEndpoints(tt.from)}); err != nil {
			t.Fatal(err)
		}
		fake.afterMutation = func(records map[string]porkbun.Record) {
			for _, r := range records {
				if r.Name == name && (r.Type == "A" || r.Type == "CNAME" || r.Type == "ALIAS") {
					return
				}
			}
			t.Errorf("from %v to %v: IPv4 clients had no answer in the middle of the change", tt.from, tt.to)
		}
		if err := applyAfterRead(prov, &plan.Changes{Delete: copyEndpoints(tt.from), Create: copyEndpoints(tt.to)}); err != nil {
			t.Fatal(err)
		}
		if got := fake.contents(name); len(got) != len(tt.to) {
			t.Errorf("records = %v, want those of %v", got, tt.to)
		}
	}
}

// With policy=upsert-only, the chart's default, ExternalDNS asks for a CNAME but
// never for the removal of the address record it replaces. That stays so on
// every cycle, so it must not cost requests or churn ownership records.
func TestLastingCNAMEConflictCostsNoWrites(t *testing.T) {
	cname := endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeCNAME, "lb.example.net")
	alias := cname.DeepCopy()
	alias.SetProviderSpecificProperty(providerSpecificAlias, "true")
	address := endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeA, "192.0.2.1")
	text := endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeTXT, "text")
	for name, tt := range map[string]struct {
		existing porkbun.Record
		desired  *endpoint.Endpoint
		held     bool
	}{
		"CNAME beside an address": {porkbun.Record{Type: "A", Content: "192.0.2.1"}, cname, true},
		"CNAME beside text":       {porkbun.Record{Type: "TXT", Content: "proof"}, cname, true},
		"address beside a CNAME":  {porkbun.Record{Type: "CNAME", Content: "old.example.net"}, address, true},
		"address beside text":     {porkbun.Record{Type: "TXT", Content: "proof"}, address, false},
		"CNAME already there":     {porkbun.Record{Type: "CNAME", Content: "lb.example.net"}, cname, false},
		"ALIAS beside IPv4":       {porkbun.Record{Type: "A", Content: "192.0.2.1"}, alias, true},
		"ALIAS beside IPv6":       {porkbun.Record{Type: "AAAA", Content: "2001:db8::1"}, alias, true},
		"ALIAS beside a CNAME":    {porkbun.Record{Type: "CNAME", Content: "old.example.net"}, alias, true},
		"ALIAS beside an ALIAS":   {porkbun.Record{Type: "ALIAS", Content: "old.example.net"}, alias, true},
		"ALIAS beside text":       {porkbun.Record{Type: "TXT", Content: "proof"}, alias, false},
		"address beside an ALIAS": {porkbun.Record{Type: "ALIAS", Content: "old.example.net"}, address, true},
		"text beside an ALIAS":    {porkbun.Record{Type: "ALIAS", Content: "old.example.net"}, text, false},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakePorkbun()
			tt.existing.Name, tt.existing.TTL = "app.example.com", "600"
			fake.seed(tt.existing)
			prov := newTestProvider(t, fake)
			ownership := endpoint.NewEndpoint("external-dns-x.app.example.com", endpoint.RecordTypeTXT, "heritage=external-dns,external-dns/owner=me")
			ownership.Labels[endpoint.OwnedRecordLabelKey] = "app.example.com"
			err := applyAfterRead(prov, &plan.Changes{Create: []*endpoint.Endpoint{tt.desired.DeepCopy(), ownership}})
			if !tt.held {
				if err != nil {
					t.Fatalf("allowed combination was refused: %v", err)
				}
				return
			}
			assertHeld(t, err, "app.example.com")
			if len(fake.writes) != 0 {
				t.Errorf("wrote %v, want nothing", fake.writes)
			}
		})
	}
}

func TestReadyReportsBusyInsteadOfWaitingForAWrite(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	if err := prov.Ready(context.Background()); err != nil {
		t.Fatalf("Ready on an idle provider: %v", err)
	}

	var during error
	fake.afterMutation = func(map[string]porkbun.Record) { during = prov.Ready(context.Background()) }
	if err := applyAfterRead(prov, &plan.Changes{Create: []*endpoint.Endpoint{
		{DNSName: "x.example.com", RecordType: "A", Targets: []string{"192.0.2.1"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(during, ErrBusy) {
		t.Fatalf("Ready during a write = %v, want ErrBusy", during)
	}
	fake.afterMutation = nil

	fake.failRetrieve.Store(true)
	if err := prov.Ready(context.Background()); err == nil || errors.Is(err, ErrBusy) {
		t.Fatalf("Ready on an unreadable zone = %v, want the real failure", err)
	}
}

// A person can add a record at Porkbun that this provider cannot parse. That
// must cost one record set, not DNS sync for the whole zone.
func TestUnreadableRecordOnlyBlocksItsOwnNameAndType(t *testing.T) {
	broken := []porkbun.Record{
		{ID: "mx", Name: "example.com", Type: "MX", Content: "not a host name", Prio: "10", TTL: "600"},
		{ID: "name", Name: "-verify.example.com", Type: "TXT", Content: "proof", TTL: "600"},
		{ID: "a", Name: "taken.example.com", Type: "A", Content: "not-an-ip", TTL: "600"},
	}
	fake := newFakePorkbun()
	fake.seed(broken...)
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})

	app := endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeA, "192.0.2.1")
	apex := endpoint.NewEndpoint("example.com", endpoint.RecordTypeA, "192.0.2.2")
	if err := reconcile(t, reg, app, apex); err != nil {
		t.Fatalf("unrelated names were blocked: %v", err)
	}
	// The planner cannot see the unreadable A record and tries to create one.
	taken := endpoint.NewEndpoint("taken.example.com", endpoint.RecordTypeA, "192.0.2.3")
	app = endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeA, "192.0.2.4")
	assertHeld(t, reconcile(t, reg, app, apex, taken), "taken.example.com")

	if got := fake.contents("app.example.com"); !reflect.DeepEqual(got, []string{"A 192.0.2.4"}) {
		t.Errorf("app = %v, want its update applied", got)
	}
	if got := fake.contents("external-dns-a.taken.example.com"); len(got) != 0 {
		t.Errorf("held name got an ownership record: %v", got)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, want := range broken {
		if got := fake.records[want.ID]; got != want {
			t.Errorf("unreadable record was changed: got %+v, want %+v", got, want)
		}
	}
}

// ExternalDNS plans from a view that can be a minute old. If a person or
// another controller has stepped in since, acting on the plan would delete or
// adopt a record that is no longer, or never was, this controller's.
func TestStalePlanIsHeldAndPlannedAgain(t *testing.T) {
	const name, ownerName = "app.example.com", "external-dns-a.app.example.com"
	foreign := endpoint.Labels{endpoint.OwnerLabelKey: "someone-else"}.SerializePlain(false)
	setContent := func(fake *fakePorkbun, recordName, content string) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for id, r := range fake.records {
			if r.Name == recordName {
				r.Content = content
				fake.records[id] = r
			}
		}
	}
	planned := func(from, to []*endpoint.Endpoint) *plan.Changes {
		return (&plan.Plan{
			Current: from, Desired: to, Policies: []plan.Policy{&plan.SyncPolicy{}},
			ManagedRecords: []string{endpoint.RecordTypeA}, OwnerID: isolationOwner,
		}).Calculate().Changes
	}
	for _, tt := range []struct {
		title     string
		exists    bool     // the record exists when the plan is made
		desired   []string // nil removes the name
		interfere func(*fakePorkbun)
		want      []string // records at the name afterwards
		wantOwner []string
	}{
		{
			"delete after ownership moved", true, nil,
			func(f *fakePorkbun) { setContent(f, ownerName, foreign) },
			[]string{"A 192.0.2.1"}, []string{"TXT " + foreign},
		},
		{
			"update after ownership moved", true, []string{"192.0.2.2"},
			func(f *fakePorkbun) { setContent(f, ownerName, foreign) },
			[]string{"A 192.0.2.1"}, []string{"TXT " + foreign},
		},
		{
			"delete after the address was edited by hand", true, nil,
			func(f *fakePorkbun) { setContent(f, name, "192.0.2.99") },
			[]string{"A 192.0.2.99"}, nil,
		},
		{
			"create after the name was taken by hand", false, []string{"192.0.2.1"},
			func(f *fakePorkbun) {
				f.seed(porkbun.Record{Name: name, Type: "A", Content: "192.0.2.99", TTL: "600"})
			},
			[]string{"A 192.0.2.99"}, []string{},
		},
		{
			"create after another controller claimed the name", false, []string{"192.0.2.1"},
			func(f *fakePorkbun) {
				f.seed(porkbun.Record{Name: ownerName, Type: "TXT", Content: foreign, TTL: "600"})
			},
			[]string{}, []string{"TXT " + foreign},
		},
	} {
		t.Run(tt.title, func(t *testing.T) {
			ctx := context.Background()
			fake := newFakePorkbun()
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
			if tt.exists {
				if err := reconcile(t, reg, endpoint.NewEndpoint(name, endpoint.RecordTypeA, "192.0.2.1")); err != nil {
					t.Fatal(err)
				}
			}
			owner := fake.contents(ownerName)
			current, err := reg.Records(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var desired []*endpoint.Endpoint
			if tt.desired != nil {
				desired, err = reg.AdjustEndpoints([]*endpoint.Endpoint{endpoint.NewEndpoint(name, endpoint.RecordTypeA, tt.desired...)})
				if err != nil {
					t.Fatal(err)
				}
			}
			changes := planned(current, desired)
			tt.interfere(fake)

			assertHeld(t, reg.ApplyChanges(ctx, changes), name)
			if got := fake.contents(name); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("records = %v, want %v", got, tt.want)
			}
			wantOwner := tt.wantOwner
			if wantOwner == nil {
				wantOwner = owner
			}
			if got := fake.contents(ownerName); !reflect.DeepEqual(got, wantOwner) {
				t.Errorf("ownership = %v, want %v", got, wantOwner)
			}

			// The next cycle plans from a fresh view and settles without a hold, unless
			// the new record would belong to the other controller.
			err = reconcile(t, reg, desired...)
			if !tt.exists && slices.Contains(wantOwner, "TXT "+foreign) {
				assertHeld(t, err, name)
			} else if err != nil {
				t.Errorf("next cycle: %v", err)
			}
		})
	}
}

func TestOwnershipValueIsReadBeforeOtherText(t *testing.T) {
	fake := newFakePorkbun()
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
	app := endpoint.NewEndpoint("app.example.com", endpoint.RecordTypeA, "192.0.2.1")
	if err := reconcile(t, reg, app); err != nil {
		t.Fatal(err)
	}
	// Sorts ahead of "heritage=external-dns,...", which used to hide the owner.
	fake.seed(porkbun.Record{Name: "external-dns-a.app.example.com", Type: "TXT", Content: "a-site-verification=1", TTL: "600"})
	current, err := reg.Records(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range current {
		if ep.DNSName == "app.example.com" && ep.Labels[endpoint.OwnerLabelKey] != isolationOwner {
			t.Fatalf("owner = %q, want %q", ep.Labels[endpoint.OwnerLabelKey], isolationOwner)
		}
	}
	if err := reconcile(t, reg); err != nil {
		t.Fatal(err)
	}
	if got := fake.contents("app.example.com"); len(got) != 0 {
		t.Fatalf("record is still there after its source was removed: %v", got)
	}
}

func TestHeldNameLogLeadsToItsObject(t *testing.T) {
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	fake := newFakePorkbun()
	fake.failCreateContent.Store("192.0.2.66")
	ep := endpoint.NewEndpoint("bad.example.com", endpoint.RecordTypeA, "192.0.2.66")
	ep.Labels[endpoint.ResourceLabelKey] = "ingress/team-a/shop"
	assertHeld(t, newTestProvider(t, fake).ApplyChanges(context.Background(), &plan.Changes{Create: []*endpoint.Endpoint{ep}}), "bad.example.com")
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.Contains(line, "name not applied") && strings.Contains(line, "bad.example.com") && strings.Contains(line, "ingress/team-a/shop") {
			return
		}
	}
	t.Fatalf("no log line names both the DNS name and its Ingress:\n%s", output.String())
}

func TestHeldErrorIsBoundedAndKeepsReasons(t *testing.T) {
	held := &HeldError{}
	for _, name := range strings.Split("a b c d e f g", " ") {
		held.Names = append(held.Names, HeldName{Name: name + ".example.com", Err: validationErrorf("reason %s", name)})
	}
	text := held.Error()
	if !strings.HasPrefix(text, "7 name(s) not applied: a.example.com: ") || !strings.HasSuffix(text, "; and 2 more") {
		t.Fatalf("summary = %q", text)
	}
	if strings.Contains(text, "f.example.com") {
		t.Fatalf("summary is not bounded: %q", text)
	}
	if len(held.Unwrap()) != 7 {
		t.Fatalf("Unwrap returned %d reasons, want 7", len(held.Unwrap()))
	}
}

// Operators rehearse upgrades and policy changes with DRY_RUN. Whatever a plan
// contains, nothing may reach Porkbun, and the log has to show what would.
func TestDryRunNeverWrites(t *testing.T) {
	seed := func(fake *fakePorkbun) {
		address := func(name string, targets ...string) *endpoint.Endpoint {
			return endpoint.NewEndpoint(name+".example.com", endpoint.RecordTypeA, targets...)
		}
		reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
		if err := reconcile(t, reg, address("gone", "192.0.2.1"), address("moved", "192.0.2.1"),
			address("grown", "192.0.2.1"), address("shrunk", "192.0.2.1", "192.0.2.2"),
			address("slower", "192.0.2.1"), address("retyped", "192.0.2.1", "192.0.2.2")); err != nil {
			t.Fatal(err)
		}
		fake.seed(porkbun.Record{Name: "slower.example.com", Type: "A", Content: "192.0.2.1", TTL: "900"}) // a duplicate
		fake.writes = nil
	}
	desired := []*endpoint.Endpoint{
		endpoint.NewEndpoint("new.example.com", endpoint.RecordTypeA, "192.0.2.1"),
		endpoint.NewEndpoint("moved.example.com", endpoint.RecordTypeA, "192.0.2.9"),
		endpoint.NewEndpoint("grown.example.com", endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2"),
		endpoint.NewEndpoint("shrunk.example.com", endpoint.RecordTypeA, "192.0.2.1"),
		endpoint.NewEndpointWithTTL("slower.example.com", endpoint.RecordTypeA, 1200, "192.0.2.1"),
		endpoint.NewEndpoint("retyped.example.com", endpoint.RecordTypeCNAME, "lb.example.net"),
	}

	written := newFakePorkbun()
	seed(written)
	if err := reconcile(t, newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, written)}), desired...); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, write := range written.writes {
		kinds[strings.Fields(write)[0]] = true
	}
	if !kinds["create"] || !kinds["edit"] || !kinds["delete"] {
		t.Fatalf("the plan only exercises %v, so this test would prove little", kinds)
	}

	fake := newFakePorkbun()
	seed(fake)
	before := len(fake.records)
	prov := newTestProvider(t, fake, func(cfg *Config) { cfg.DryRun = true })
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov})
	for cycle := range 2 {
		if err := reconcile(t, reg, desired...); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}
	if len(fake.writes) != 0 || len(fake.records) != before {
		t.Fatalf("dry run wrote to Porkbun: %v", fake.writes)
	}
}

// During an outage nothing may be mistaken for an empty zone.
func TestUnreadableZoneFailsWithoutWrites(t *testing.T) {
	for name, status := range map[string]int{"outage": http.StatusServiceUnavailable, "revoked key": http.StatusForbidden} {
		t.Run(name, func(t *testing.T) {
			fake := newFakePorkbun()
			prov := newTestProvider(t, fake)
			fake.failStatus.Store(int32(status))
			fake.failRetrieve.Store(true)
			if eps, err := prov.Records(context.Background()); err == nil {
				t.Errorf("Records returned %d endpoints and no error", len(eps))
			}
			err := applyAfterRead(prov, &plan.Changes{Create: []*endpoint.Endpoint{
				{DNSName: "x.example.com", RecordType: "A", Targets: []string{"192.0.2.1"}},
			}})
			var held *HeldError
			if err == nil || errors.As(err, &held) {
				t.Errorf("ApplyChanges = %v, want a failure of the whole batch", err)
			}
			if len(fake.writes) != 0 {
				t.Errorf("wrote without knowing what the zone holds: %v", fake.writes)
			}
			fake.failRetrieve.Store(false)
			if err := prov.Ready(context.Background()); err != nil {
				t.Errorf("Ready after recovery: %v", err)
			}
		})
	}
}

// A revoked key must show up at once, not when the cached view expires.
func TestFailedApplyDropsTheCachedView(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake, func(cfg *Config) { cfg.CacheTTL = time.Hour })
	if err := prov.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.failStatus.Store(http.StatusForbidden)
	fake.failRetrieve.Store(true)
	if err := prov.Ready(context.Background()); err != nil {
		t.Fatalf("Ready did not use the cached view: %v", err)
	}
	_ = applyAfterRead(prov, &plan.Changes{Create: []*endpoint.Endpoint{
		{DNSName: "x.example.com", RecordType: "A", Targets: []string{"192.0.2.1"}},
	}})
	if err := prov.Ready(context.Background()); err == nil {
		t.Fatal("still ready after Porkbun refused the key")
	}
}
