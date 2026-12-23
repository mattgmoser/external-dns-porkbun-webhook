package provider

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/pkg/apis/externaldns"
	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/registry"
	"sigs.k8s.io/external-dns/registry/mapper"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

const (
	app      = "app.example.com"
	appOwner = "external-dns-a.app.example.com"
)

func isolated(t *testing.T, options ...func(*Config)) (*fakePorkbun, *Provider, registry.Registry) {
	t.Helper()
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake, options...)
	return fake, prov, newTXTRegistry(t, upstreamProviderAdapter{provider: prov})
}

func address(name, target string) *endpoint.Endpoint {
	recordType := endpoint.RecordTypeA
	if strings.Contains(target, ":") {
		recordType = endpoint.RecordTypeAAAA
	}
	return endpoint.NewEndpoint(name, recordType, target)
}

func ownedBy(owner string) string {
	return endpoint.Labels{endpoint.OwnerLabelKey: owner}.SerializePlain(false)
}

func (f *fakePorkbun) removeByName(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, r := range f.records {
		if r.Name == name {
			delete(f.records, id)
		}
	}
}

// stopWaiting lets the time run out for every write without a clear answer.
func (p *Provider) stopWaiting() {
	for _, open := range p.unsettled {
		open.until = time.Now().Add(-time.Second)
	}
}

func assertContents(t *testing.T, fake *fakePorkbun, name string, want ...string) {
	t.Helper()
	if got := fake.contents(name); !reflect.DeepEqual(got, append([]string{}, want...)) {
		t.Errorf("%s holds %v, want %v", name, got, want)
	}
}

// ExternalDNS compares names after an IDNA conversion. It can plan a change from
// one spelling to another as a delete plus a create, and applying only the
// delete would take the name offline.
func TestSpellingsOfOneNameStayTogether(t *testing.T) {
	for stored, wanted := range map[string]string{
		"xn--bcher-kva.example.com":   "bücher.example.com",
		"*.xn--bcher-kva.example.com": "*.bücher.example.com",
		"www.example.com":             "ｗｗｗ.example.com",
		"strasse.example.com":         "straße.example.com", // one name to ExternalDNS
		"xn--strae-oqa.example.com":   "straße.example.com", // one name to everyone else
		// The conversions report an error for these, but still give the name.
		"ab--cd.xn--strae-oqa.example.com": "ab--cd.straße.example.com",
		"app.xn--strae-oqa.example.com":    "app.straße.example.com。",
		"dots.example.com":                 "dots.example.com..",
		"dots.xn--bcher-kva.example.com":   "dots.bücher.example.com..",
		"xn--i-9bb.example.com":            "İ.example.com",
	} {
		t.Run(stored, func(t *testing.T) {
			fake, prov, reg := isolated(t)
			if err := reconcile(t, reg, address(stored, "192.0.2.1")); err != nil {
				t.Fatal(err)
			}
			cname := endpoint.NewEndpoint(wanted, endpoint.RecordTypeCNAME, "lb.example.net")
			cname.DNSName = wanted // the constructor removes a final dot
			err := reconcile(t, reg, cname)
			var held *HeldError
			if !errors.As(err, &held) {
				t.Errorf("error = %v, want the name to be held", err)
			}
			assertContents(t, fake, stored, "A 192.0.2.1")

			// The same without the help of AdjustEndpoints.
			if plannerKey(stored) != plannerKey(wanted) {
				return
			}
			batches, err := prov.splitByName(&plan.Changes{
				Delete: []*endpoint.Endpoint{address(stored, "192.0.2.1")},
				Create: []*endpoint.Endpoint{cname},
			})
			if err != nil || len(batches) != 1 || batches[0].err == nil {
				t.Errorf("batches = %+v, error %v; want one that is held", batches, err)
			}
		})
	}
}

// ExternalDNS ignores only what the filter it was given does not match. The
// webhook drops what Manages does not accept, so Manages must not be narrower.
func TestManagesEveryNameTheServedFilterMatches(t *testing.T) {
	pieces := []string{"a", "B", "ü", "Ü", "ß", "ς", "ａ", "İ", "\u00ad", "\u200d", "\u0301", "。", ".", ".", "-", "_", "*", " ", "xn--", "bücher", "xn--bcher-kva", "apps"}
	parents := []string{".apps.xn--bcher-kva.example", ".apps.bücher.example", ".APPS.BÜCHER.example.", "apps.bücher.example", ".bücher.example", ".apps.example"}
	prov := newTestProvider(t, newFakePorkbun(), func(cfg *Config) {
		cfg.Domain = "xn--bcher-kva.example"
		cfg.DomainFilter = endpoint.NewDomainFilter([]string{"apps.xn--bcher-kva.example"})
	})
	log.SetLevel(log.ErrorLevel) // the filter warns about names it cannot convert
	defer log.SetLevel(log.InfoLevel)
	r := rand.New(rand.NewSource(1))
	matched := 0
	for range 20000 {
		name := ""
		for range r.Intn(5) {
			name += pieces[r.Intn(len(pieces))]
		}
		name += parents[r.Intn(len(parents))]
		if !prov.GetDomainFilter().Match(name) {
			continue
		}
		matched++
		if !prov.Manages(name) {
			t.Fatalf("Manages(%q) = false, but the filter served to ExternalDNS matches it", name)
		}
	}
	if matched < 5000 {
		t.Fatalf("the filter matched only %d names, so this proves little", matched)
	}
	if prov.Manages("other.bücher.example") {
		t.Error("Manages accepts a name outside the domain filter")
	}
}

func TestDeleteAndCreateOfOneRecordIsRefused(t *testing.T) {
	fake, prov, reg := isolated(t)
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	err := applyAfterRead(prov, &plan.Changes{
		Delete: []*endpoint.Endpoint{address(app, "192.0.2.1")},
		Create: []*endpoint.Endpoint{address(app, "192.0.2.1")},
	})
	assertHeld(t, err, app)
	assertContents(t, fake, app, "A 192.0.2.1")
}

// A name whose only endpoint has a type this provider cannot publish would
// otherwise just lose the records it has.
func TestUnsupportedTypeDoesNotReplaceARecord(t *testing.T) {
	fake, _, reg := isolated(t)
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	dname := endpoint.NewEndpoint(app, "DNAME", "host.example.net")
	assertHeld(t, reconcile(t, reg, dname), app)
	// ExternalDNS does not manage TXT records unless told to, so this changes nothing.
	assertHeld(t, reconcile(t, reg, dname, endpoint.NewEndpoint(app, "TXT", "text")), app)
	assertContents(t, fake, app, "A 192.0.2.1")
}

// Between ExternalDNS's read and its write, someone else can step in.
func TestPlanIsHeldIfItsNameChanged(t *testing.T) {
	orphan := []porkbun.Record{{Name: appOwner, Type: "TXT", Content: ownedBy(isolationOwner), TTL: "600"}}
	text := porkbun.Record{Name: appOwner, Type: "TXT", Content: "zz-verification=1", TTL: "600"}
	competing := porkbun.Record{Name: appOwner, Type: "TXT", Content: ownedBy("z-someone-else"), TTL: "600"}
	replaceOwner := func(with ...porkbun.Record) func(*fakePorkbun) {
		return func(f *fakePorkbun) {
			f.removeByName(appOwner)
			f.seed(with...)
		}
	}
	for _, tt := range []struct {
		title     string
		before    []porkbun.Record
		exists    bool
		desired   []*endpoint.Endpoint
		interfere func(*fakePorkbun)
		want      []string
		// The next cycle cannot tell a record put back by hand from its own, because
		// the ownership record is still there. It only must not act on the old plan.
		keepsOwner bool
		staysHeld  bool // until a person has decided whose name it is
	}{
		{
			title: "its other record type was handed over", exists: true,
			desired:   []*endpoint.Endpoint{address(app, "192.0.2.1"), address(app, "2001:db8::1")},
			interfere: replaceOwner(competing),
			want:      []string{"A 192.0.2.1"},
		},
		{
			title: "a second owner claims the ownership record it counted on", before: orphan,
			desired:   []*endpoint.Endpoint{address(app, "192.0.2.1")},
			interfere: func(f *fakePorkbun) { f.seed(competing) },
			staysHeld: true,
		},
		{
			title: "replaced by hand with the same address", exists: true,
			interfere: func(f *fakePorkbun) {
				f.removeByName(app)
				f.seed(porkbun.Record{Name: app, Type: "A", Content: "192.0.2.1", TTL: "600"})
			},
			want:       []string{"A 192.0.2.1"},
			keepsOwner: true,
		},
		{
			title: "taken over by an owner whose name differs only in spaces", exists: true,
			interfere: replaceOwner(porkbun.Record{Name: appOwner, Type: "TXT", Content: ownedBy(isolationOwner) + " ", TTL: "600"}),
			want:      []string{"A 192.0.2.1"},
		},
		{
			title: "the ownership record it counted on was taken over", before: orphan,
			desired:   []*endpoint.Endpoint{address(app, "192.0.2.1")},
			interfere: replaceOwner(porkbun.Record{Name: appOwner, Type: "TXT", Content: ownedBy("someone-else"), TTL: "600"}),
			staysHeld: true,
		},
		{
			title: "the ownership record it counted on is gone, other text is not", before: append(orphan[:1:1], text),
			desired:   []*endpoint.Endpoint{address(app, "192.0.2.1")},
			interfere: replaceOwner(text),
		},
		{
			title: "handed to another controller", exists: true,
			interfere: func(f *fakePorkbun) {
				f.removeByName(appOwner)
				f.seed(porkbun.Record{Name: "theirs-a.app.example.com", Type: "TXT", Content: ownedBy("someone-else"), TTL: "600"})
			},
			want: []string{"A 192.0.2.1"},
		},
		{
			title: "the same address added by hand", desired: []*endpoint.Endpoint{address(app, "192.0.2.1")},
			interfere: func(f *fakePorkbun) {
				f.seed(porkbun.Record{Name: app, Type: "A", Content: "192.0.2.1", TTL: "600"})
			},
			want: []string{"A 192.0.2.1"},
		},
		{
			title:     "the ownership record it counted on is gone",
			before:    orphan,
			desired:   []*endpoint.Endpoint{address(app, "192.0.2.1")},
			interfere: replaceOwner(),
		},
	} {
		t.Run(tt.title, func(t *testing.T) {
			fake, _, reg := isolated(t)
			fake.seed(tt.before...)
			if tt.exists {
				if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
					t.Fatal(err)
				}
			}
			changes := planCycle(t, reg, tt.desired...)
			tt.interfere(fake)
			writes := len(fake.writes)
			assertHeld(t, reg.ApplyChanges(context.Background(), changes), app)
			if len(fake.writes) != writes {
				t.Errorf("a held name was written to: %v", fake.writes[writes:])
			}
			assertContents(t, fake, app, tt.want...)
			switch err := reconcile(t, reg, tt.desired...); {
			case tt.staysHeld:
				assertHeld(t, err, app)
				assertContents(t, fake, app, tt.want...)
			case err != nil && !tt.keepsOwner:
				t.Errorf("next cycle: %v", err)
			}
		})
	}
}

func TestHarmlessChangesDoNotHoldAName(t *testing.T) {
	encrypted := func(cfg *externaldns.Config) {
		cfg.TXTEncryptEnabled, cfg.TXTEncryptAESKey = true, strings.Repeat("k", 32)
	}
	for _, tt := range []struct {
		title     string
		options   []func(*externaldns.Config)
		prepare   func(*fakePorkbun)
		interfere func(*fakePorkbun)
	}{
		{title: "a TTL edited by hand", interfere: func(f *fakePorkbun) {
			f.mu.Lock()
			defer f.mu.Unlock()
			for id, r := range f.records {
				r.TTL = "3600"
				f.records[id] = r
			}
		}},
		{title: "another name changed", interfere: func(f *fakePorkbun) {
			f.seed(porkbun.Record{Name: "_acme-challenge.app.example.com", Type: "TXT", Content: "token", TTL: "600"})
		}},
		{title: "text beside the ownership value", prepare: func(f *fakePorkbun) {
			f.seed(porkbun.Record{Name: appOwner, Type: "TXT", Content: "zz-verification=1", TTL: "600"})
		}},
		{title: "text beside an encrypted ownership value", options: []func(*externaldns.Config){encrypted}, prepare: func(f *fakePorkbun) {
			f.seed(porkbun.Record{Name: appOwner, Type: "TXT", Content: "zz-verification=1", TTL: "600"})
		}},
	} {
		t.Run(tt.title, func(t *testing.T) {
			fake := newFakePorkbun()
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)}, tt.options...)
			if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				tt.prepare(fake)
			}
			changes := planCycle(t, reg, address(app, "192.0.2.2"))
			if tt.interfere != nil {
				tt.interfere(fake)
			}
			if err := reg.ApplyChanges(context.Background(), changes); err != nil {
				t.Fatal(err)
			}
			assertContents(t, fake, app, "A 192.0.2.2")
		})
	}
}

// ExternalDNS reads one ownership value per name. A second one of the same owner
// must not outlive the record and claim whatever is added there by hand.
func TestSecondOwnershipValueGoesWithTheFirst(t *testing.T) {
	second := porkbun.Record{Name: appOwner, Type: "TXT", TTL: "600",
		Content: "heritage=external-dns,external-dns/owner=" + isolationOwner + ",external-dns/resource=ingress/default/old"}
	t.Run("delete", func(t *testing.T) {
		fake, _, reg := isolated(t)
		if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
			t.Fatal(err)
		}
		fake.seed(second)
		if err := reconcile(t, reg); err != nil {
			t.Fatal(err)
		}
		assertFakeRecordTypes(t, fake, map[string]int{})
	})
	t.Run("update", func(t *testing.T) {
		fake, _, reg := isolated(t)
		if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
			t.Fatal(err)
		}
		fake.seed(second)
		if err := reconcile(t, reg, address(app, "192.0.2.2")); err != nil {
			t.Fatal(err)
		}
		if got := fake.contents(appOwner); len(got) != 1 {
			t.Errorf("ownership = %v, want one value", got)
		}
	})
}

// After a write without a clear answer, the ownership record may or may not have
// its record. Until that is known, nothing may touch the name, and only Records
// may clean up: ExternalDNS leaves an ownership record it has seen out of the
// create, so removing it later would leave the new record without an owner.
func TestUnclearWriteHoldsOnlyItsName(t *testing.T) {
	fake, prov, reg := isolated(t)
	fake.failStatus.Store(http.StatusServiceUnavailable)
	fake.failCreateContent.Store("192.0.2.1")
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err == nil {
		t.Fatal("the unanswered create succeeded")
	}
	fake.failCreateContent.Store("")

	other := address("other.example.com", "192.0.2.9")
	changes := planCycle(t, reg, address(app, "192.0.2.1"), other)
	prov.stopWaiting() // between the read and the write
	if err := prov.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertContents(t, fake, appOwner, "TXT "+ownedBy(isolationOwner))
	assertHeld(t, reg.ApplyChanges(context.Background(), changes), app)
	assertContents(t, fake, app)
	assertContents(t, fake, "other.example.com", "A 192.0.2.9")

	if err := reconcile(t, reg, address(app, "192.0.2.1"), other); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{"A": 2, "TXT": 2})
}

// During an outage every request takes its full time to fail, and ExternalDNS
// does not wait forever for the answer to its read.
func TestCleanupStopsAtTheFirstDeadRequest(t *testing.T) {
	fake, prov, reg := isolated(t)
	for i := range 3 {
		name := fmt.Sprintf("n%d.example.com", i)
		ownership := endpoint.NewEndpoint("external-dns-a."+name, endpoint.RecordTypeTXT, ownedBy(isolationOwner))
		fake.seed(porkbun.Record{ID: name, Name: ownership.DNSName, Type: "TXT", Content: ownership.Targets[0], TTL: "600"})
		prov.unsettled[name] = &unsettled{claims: []claim{{ownership: ownership, written: []string{name}, protected: recordSet{name, "A"}}}}
	}
	fake.failStatus.Store(http.StatusServiceUnavailable)
	fake.failDeleteType.Store("TXT")
	attempts := 0
	fake.interceptWrite = func() int { attempts++; return 0 }
	if _, err := reg.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || len(prov.unsettled) != 3 {
		t.Errorf("%d attempts and %d names left, want 1 and 3", attempts, len(prov.unsettled))
	}
	fake.failDeleteType.Store("")
	if _, err := reg.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if attempts != 4 || len(prov.unsettled) != 0 {
		t.Errorf("%d attempts and %d names left, want 4 and none", attempts, len(prov.unsettled))
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

// A person can add a record just when Porkbun refuses ours. It must not be taken
// for ours, or the next sync would delete it.
func TestRecordAddedByHandIsNotMistakenForARefusedOne(t *testing.T) {
	for _, target := range []string{"192.0.2.1", "192.0.2.99"} {
		t.Run("refused create, "+target, func(t *testing.T) {
			fake, _, reg := isolated(t)
			fake.failCreateType.Store("A")
			writes := 0
			fake.interceptWrite = func() int {
				if writes++; writes == 2 {
					fake.seed(porkbun.Record{Name: app, Type: "A", Content: target, TTL: "600"})
				}
				return 0
			}
			assertHeld(t, reconcile(t, reg, address(app, "192.0.2.1")), app)
			assertContents(t, fake, appOwner)
			if err := reconcile(t, reg); err != nil {
				t.Fatal(err)
			}
			assertContents(t, fake, app, "A "+target)
		})
	}
	t.Run("ownership record that could not be deleted", func(t *testing.T) {
		fake, _, reg := isolated(t)
		if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
			t.Fatal(err)
		}
		fake.failDeleteType.Store("TXT")
		assertHeld(t, reconcile(t, reg), app)
		fake.seed(porkbun.Record{Name: app, Type: "A", Content: "192.0.2.99", TTL: "600"})
		assertHeld(t, reconcile(t, reg), app) // still refused, and ExternalDNS plans to delete the record
		fake.failDeleteType.Store("")
		if err := reconcile(t, reg); err != nil {
			t.Fatal(err)
		}
		assertContents(t, fake, app, "A 192.0.2.99")
		assertContents(t, fake, appOwner)
	})
}

// An edit that changes only the TTL shows no new address. It can still arrive
// after the next change, and would undo it, because that change edits the same
// record.
func TestLateEditCannotUndoTheNextChange(t *testing.T) {
	fake, _, reg := isolated(t)
	with := func(ttl endpoint.TTL) *endpoint.Endpoint {
		ep := address(app, "192.0.2.1")
		ep.RecordTTL = ttl
		return ep
	}
	if err := reconcile(t, reg, with(600)); err != nil {
		t.Fatal(err)
	}
	fake.failStatus.Store(http.StatusServiceUnavailable)
	fake.failEditType.Store("A")
	if err := reconcile(t, reg, with(900)); err == nil {
		t.Fatal("the unanswered edit succeeded")
	}
	fake.failEditType.Store("")
	cname := endpoint.NewEndpoint(app, endpoint.RecordTypeCNAME, "lb.example.net")
	assertHeld(t, reconcile(t, reg, cname), app)

	fake.mu.Lock()
	for id, r := range fake.records {
		if r.Type == "A" {
			r.TTL = "900" // it does take effect
			fake.records[id] = r
		}
	}
	fake.mu.Unlock()
	if err := reconcile(t, reg, cname); err != nil {
		t.Fatal(err)
	}
	assertContents(t, fake, app, "CNAME lb.example.net")
}

// Porkbun deleted the record without saying so, and someone has put the same
// address back since. That one is theirs.
func TestRecordPutBackByHandSurvivesALateDelete(t *testing.T) {
	fake, _, reg := isolated(t)
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	fake.failStatus.Store(http.StatusServiceUnavailable)
	fake.failDeleteType.Store("A")
	if err := reconcile(t, reg); err == nil {
		t.Fatal("the unanswered delete succeeded")
	}
	fake.failDeleteType.Store("")
	fake.removeByName(app)
	fake.seed(porkbun.Record{Name: app, Type: "A", Content: "192.0.2.1", TTL: "600"})
	if err := reconcile(t, reg); err != nil {
		t.Fatal(err)
	}
	assertContents(t, fake, app, "A 192.0.2.1")
	assertContents(t, fake, appOwner)
}

// While an ownership record waits to be removed, someone can repair the name by
// putting back both records. The cleanup must only remove what it was about.
func TestCleanupSparesANewOwnershipRecord(t *testing.T) {
	fake, _, reg := isolated(t)
	fake.failCreateType.Store("A")
	fake.failDeleteType.Store("TXT")
	assertHeld(t, reconcile(t, reg, address(app, "192.0.2.1")), app)
	fake.failCreateType.Store("")
	fake.failDeleteType.Store("")
	fake.removeByName(appOwner)
	restored := ownedBy(isolationOwner) + ",external-dns/resource=ingress/default/restored"
	fake.seed(
		porkbun.Record{Name: app, Type: "A", Content: "192.0.2.2", TTL: "600"},
		porkbun.Record{Name: appOwner, Type: "TXT", Content: restored, TTL: "600"})
	if err := reconcile(t, reg, address(app, "192.0.2.2")); err != nil {
		t.Fatal(err)
	}
	assertContents(t, fake, app, "A 192.0.2.2")
	if got := fake.contents(appOwner); len(got) != 1 {
		t.Errorf("ownership = %v, want the restored record", got)
	}
}

// The unclear request can be about one of several records. If the name is
// removed before that record appears, it would come up without an owner.
func TestUnclearSecondTargetHoldsItsName(t *testing.T) {
	both := endpoint.NewEndpoint(app, endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2")
	for title, before := range map[string][]*endpoint.Endpoint{"create": nil, "update": {address(app, "192.0.2.1")}} {
		t.Run(title, func(t *testing.T) {
			fake, prov, reg := isolated(t)
			if err := reconcile(t, reg, before...); err != nil {
				t.Fatal(err)
			}
			fake.failStatus.Store(http.StatusGatewayTimeout)
			fake.failCreateContent.Store("192.0.2.2")
			if err := reconcile(t, reg, both); err == nil {
				t.Fatal("the unanswered create succeeded")
			}
			fake.failCreateContent.Store("")
			assertHeld(t, reconcile(t, reg), app) // the source is gone
			assertContents(t, fake, app, "A 192.0.2.1")

			fake.seed(porkbun.Record{Name: app, Type: "A", Content: "192.0.2.2", TTL: "600"}) // it did take effect
			if err := reconcile(t, reg); err != nil {
				t.Fatal(err)
			}
			assertFakeRecordTypes(t, fake, map[string]int{})
			if len(prov.unsettled) != 0 {
				t.Errorf("still waiting for %v", prov.unsettled)
			}
		})
	}
}

func TestUnclearDeleteHoldsItsName(t *testing.T) {
	fake, _, reg := isolated(t)
	if err := reconcile(t, reg, endpoint.NewEndpoint(app, endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2")); err != nil {
		t.Fatal(err)
	}
	fake.failStatus.Store(http.StatusBadGateway)
	fake.failDeleteContent.Store("192.0.2.2")
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err == nil {
		t.Fatal("the unanswered delete succeeded")
	}
	fake.failDeleteContent.Store("")
	assertHeld(t, reconcile(t, reg, address(app, "192.0.2.3")), app)
	assertContents(t, fake, app, "A 192.0.2.1", "A 192.0.2.2")
	fake.mu.Lock()
	for id, r := range fake.records {
		if r.Content == "192.0.2.2" {
			delete(fake.records, id) // it did take effect
		}
	}
	fake.mu.Unlock()
	if err := reconcile(t, reg, address(app, "192.0.2.3")); err != nil {
		t.Fatal(err)
	}
	assertContents(t, fake, app, "A 192.0.2.3")
}

// If the webhook restarts between ExternalDNS's read and its write, it does not
// know what the plan was based on.
func TestPlanWithoutAReadIsCheckedAgainstTheOwnershipRecord(t *testing.T) {
	fake, _, reg := isolated(t)
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	changes := planCycle(t, reg)
	fake.removeByName(appOwner)
	fake.seed(porkbun.Record{Name: "theirs-a.app.example.com", Type: "TXT", Content: ownedBy("someone-else"), TTL: "600"})
	restarted := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)})
	assertHeld(t, restarted.ApplyChanges(context.Background(), changes), app)
	assertContents(t, fake, app, "A 192.0.2.1")

	// A create without its ownership record counts on one that may be gone.
	err := newTestProvider(t, fake).ApplyChanges(context.Background(), &plan.Changes{Create: []*endpoint.Endpoint{address("new.example.com", "192.0.2.1")}})
	assertHeld(t, err, "new.example.com")
}

// An outage can begin right after a refusal, while its ownership record is being
// removed. The next names would only add to the mess.
func TestOutageWhileSettlingStopsTheBatch(t *testing.T) {
	fake, _, reg := isolated(t)
	fake.failCreateType.Store("A")
	var writes []string
	fake.interceptWrite = func() int {
		writes = append(writes, "")
		if len(writes) > 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	changes := planCycle(t, reg, address("a.example.com", "192.0.2.1"), address("b.example.com", "192.0.2.1"))
	if err := reg.ApplyChanges(context.Background(), changes); err == nil || rejectsOneName(err) {
		t.Errorf("error = %v, want one that stops the batch", err)
	}
	if len(writes) != 3 {
		t.Errorf("%d writes, want one name's ownership record, its address and one try to clean up", len(writes))
	}
}

func TestRefusedCleanupCostsNoExtraRead(t *testing.T) {
	fake, _, reg := isolated(t, func(cfg *Config) { cfg.CacheTTL = time.Hour })
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	fake.failDeleteType.Store("TXT")
	assertHeld(t, reconcile(t, reg), app)
	before := fake.calls.Load()
	if _, err := reg.Records(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fake.calls.Load() - before; got != 2 {
		t.Errorf("%d requests, want one read and one refused delete", got)
	}
}

// Porkbun may carry out a delete and never say so. The ownership record has to
// go as well, before the process ends and forgets about it.
func TestUnansweredDeleteTakesItsOwnershipRecordAlong(t *testing.T) {
	fake, _, reg := isolated(t)
	if err := reconcile(t, reg, address(app, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	fake.failStatus.Store(http.StatusBadGateway)
	fake.failDeleteType.Store("A")
	changes := planCycle(t, reg)
	reads := 0
	fake.beforeRetrieve = func() {
		if reads++; reads == 2 { // the one that settles the failed delete
			fake.removeByName(app)
		}
	}
	if err := reg.ApplyChanges(context.Background(), changes); err == nil {
		t.Fatal("the unanswered delete succeeded")
	}
	assertFakeRecordTypes(t, fake, map[string]int{})
}

// ExternalDNS leaves out ownership records that exist already. The remaining one
// must still be matched to its own record type, whatever prefix or suffix is in
// use. Hostnames that look like a record type must not confuse it.
func TestLoneOwnershipRecordIsMatchedToItsType(t *testing.T) {
	hosts := []string{app, "a.example.com", "aaaa.example.com", "example.com"}
	for _, affix := range []struct{ prefix, suffix string }{
		{prefix: "external-dns-%{record_type}."}, {prefix: "%{record_type}-txt-"}, {prefix: "aaa-%{record_type}."}, {prefix: "a."}, {},
		{suffix: "-%{record_type}-dns"}, {suffix: "-dns"},
	} {
		names := mapper.NewAffixNameMapper(affix.prefix, affix.suffix, "")
		for _, host := range hosts {
			for _, lone := range []string{"A", "AAAA"} {
				// The zone has every ownership record there can be, except this one.
				var zone []porkbun.Record
				for _, name := range hosts {
					for _, recordType := range []string{"A", "AAAA"} {
						if owner := names.ToTXTName(name, recordType); owner != names.ToTXTName(host, lone) {
							zone = append(zone, porkbun.Record{ID: owner, Name: owner, Type: "TXT", Content: ownedBy(isolationOwner)})
						}
					}
				}
				// Other text at names that would fit must not count.
				decoy := strings.Replace(names.ToTXTName(host, lone), "a", "aaaa", 1)
				zone = append(zone, porkbun.Record{ID: "decoy", Name: decoy, Type: "TXT", Content: "zz-verification=1"})
				ownership := endpoint.NewEndpoint(names.ToTXTName(host, lone), endpoint.RecordTypeTXT, ownedBy(isolationOwner))
				ownership.Labels[endpoint.OwnedRecordLabelKey] = host
				idx := indexRecords(zone)
				got := idx.protectedSet(ownership, []*endpoint.Endpoint{address(host, "192.0.2.1"), address(host, "2001:db8::1"), ownership})
				if want := (recordSet{host, lone}); got != want {
					t.Errorf("prefix %q, suffix %q: %s protects %v, want %v", affix.prefix, affix.suffix, ownership.DNSName, got, want)
				}
			}
		}
	}
}

// If only one of two record types is refused, its ownership record has to go and
// the other one has to stay, also when ExternalDNS sent only one of the two.
func TestRefusedRecordTypeTakesItsOwnershipRecordAlong(t *testing.T) {
	for exists, missing := range map[string]string{"A": "AAAA", "AAAA": "A"} {
		t.Run(missing, func(t *testing.T) {
			fake, _, reg := isolated(t)
			owner := func(recordType string) string { return "external-dns-" + strings.ToLower(recordType) + "." + app }
			fake.seed(porkbun.Record{Name: owner(exists), Type: "TXT", Content: ownedBy(isolationOwner), TTL: "600"})
			fake.failCreateType.Store(missing)
			assertHeld(t, reconcile(t, reg, address(app, "192.0.2.1"), address(app, "2001:db8::1")), app)
			assertContents(t, fake, owner(missing))
			assertContents(t, fake, owner(exists), "TXT "+ownedBy(isolationOwner))
		})
	}
}

// A CNAME cannot share its name. What stands in its way has to be known before
// the old records are touched, and as much as possible of them has to survive a
// refusal.
func TestChangeToCNAMEKeepsAnAnswer(t *testing.T) {
	cname := endpoint.NewEndpoint(app, endpoint.RecordTypeCNAME, "lb.example.net")
	for title, record := range map[string]porkbun.Record{
		"a type this provider does not manage":    {Name: app, Type: "OPENPGPKEY", Content: "a2V5", TTL: "600"},
		"a record that this provider cannot read": {Name: app, Type: "MX", Content: "not a host name", Prio: "10", TTL: "600"},
	} {
		t.Run(title+" is in the way", func(t *testing.T) {
			fake, _, reg := isolated(t)
			if err := reconcile(t, reg, endpoint.NewEndpoint(app, endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2")); err != nil {
				t.Fatal(err)
			}
			fake.seed(record)
			writes := len(fake.writes)
			assertHeld(t, reconcile(t, reg, cname), app)
			if len(fake.writes) != writes {
				t.Errorf("a change that cannot work was started: %v", fake.writes[writes:])
			}
		})
	}
	t.Run("refused with IPv4 and IPv6", func(t *testing.T) {
		fake, _, reg := isolated(t)
		if err := reconcile(t, reg, address(app, "2001:db8::1"), address(app, "192.0.2.1")); err != nil {
			t.Fatal(err)
		}
		fake.failEditContent.Store("lb.example.net")
		assertHeld(t, reconcile(t, reg, cname), app)
		assertContents(t, fake, app, "A 192.0.2.1")
		assertFakeRecordTypes(t, fake, map[string]int{"A": 1, "TXT": 1})
	})
	t.Run("an ALIAS at the apex replaces the addresses beside other records", func(t *testing.T) {
		fake, _, reg := isolated(t)
		if err := reconcile(t, reg, endpoint.NewEndpoint("example.com", endpoint.RecordTypeA, "192.0.2.1", "192.0.2.2"), address("example.com", "2001:db8::1")); err != nil {
			t.Fatal(err)
		}
		fake.seed(
			porkbun.Record{Name: "example.com", Type: "MX", Content: "mail.example.net", Prio: "10", TTL: "600"},
			porkbun.Record{Name: "example.com", Type: "TXT", Content: "v=spf1 -all", TTL: "600"})
		fake.failEditContent.Store("lb.example.net")
		apex := endpoint.NewEndpoint("example.com", endpoint.RecordTypeCNAME, "lb.example.net")
		assertHeld(t, reconcile(t, reg, apex), "example.com")
		assertContents(t, fake, "example.com", "A 192.0.2.2", "MX mail.example.net", "TXT v=spf1 -all")
		fake.failEditContent.Store("")
		if err := reconcile(t, reg, apex); err != nil {
			t.Fatal(err)
		}
		assertContents(t, fake, "example.com", "ALIAS lb.example.net", "MX mail.example.net", "TXT v=spf1 -all")
		writes := len(fake.writes)
		if err := reconcile(t, reg, apex); err != nil || len(fake.writes) != writes {
			t.Errorf("did not converge: err = %v, writes = %v", err, fake.writes[writes:])
		}
	})
}

// Two ownership records with different owners would make both controllers take
// the name for theirs. ExternalDNS asks for this if its source spells the name in
// capitals: it then does not find the record that is there.
func TestOwnershipRecordOfAnotherOwnerIsRespected(t *testing.T) {
	fake, _, reg := isolated(t)
	fake.seed(porkbun.Record{Name: appOwner, Type: "TXT", Content: ownedBy("someone-else"), TTL: "600"})
	assertHeld(t, reconcile(t, reg, address("App.Example.com", "192.0.2.1")), app)
	assertContents(t, fake, appOwner, "TXT "+ownedBy("someone-else"))
	assertContents(t, fake, app)

	// With both there already, ExternalDNS takes the record for its own.
	fake.seed(
		porkbun.Record{Name: app, Type: "A", Content: "192.0.2.1", TTL: "600"},
		porkbun.Record{Name: appOwner, Type: "TXT", Content: ownedBy(isolationOwner), TTL: "600"})
	assertHeld(t, reconcile(t, reg, address(app, "192.0.2.2")), app)
	assertHeld(t, reconcile(t, reg), app)
	assertContents(t, fake, app, "A 192.0.2.1")
}

// settle runs when a request has failed, and often that is because its context
// has ended. What it cannot read counts as present.
func TestSettleOutlivesTheRequest(t *testing.T) {
	ownership := endpoint.NewEndpoint(appOwner, endpoint.RecordTypeTXT, ownedBy(isolationOwner))
	ownership.Labels[endpoint.OwnedRecordLabelKey] = app
	for title, tt := range map[string]struct {
		record string
		want   int
	}{"no record": {"", 0}, "unreadable record": {"not an address", 1}} {
		t.Run(title, func(t *testing.T) {
			fake, prov, _ := isolated(t)
			fake.seed(porkbun.Record{Name: appOwner, Type: "TXT", Content: ownedBy(isolationOwner), TTL: "600"})
			if tt.record != "" {
				fake.seed(porkbun.Record{Name: app, Type: "A", Content: tt.record, TTL: "600"})
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			zone, err := prov.freshIndex(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			batch := &nameBatch{name: app, changes: plan.Changes{Create: []*endpoint.Endpoint{address(app, "192.0.2.1"), ownership}}}
			cause := errors.New("the write failed")
			err = prov.settle(ctx, batch, &zone, cause)
			if err != cause {
				t.Errorf("error = %v, want only the cause", err)
			}
			if got := fake.contents(appOwner); len(got) != tt.want {
				t.Errorf("ownership = %v, want %d", got, tt.want)
			}
		})
	}
}

// In a zone that has reached Porkbun's limit, every new name is refused in every
// cycle. At 1.1 seconds per request that must not cost more than it has to.
func TestRefusedNewNameCostsOneRequest(t *testing.T) {
	fake, _, reg := isolated(t)
	fake.failCreate.Store(true)
	var wanted []*endpoint.Endpoint
	for i := range 5 {
		wanted = append(wanted, address(fmt.Sprintf("n%d.example.com", i), "192.0.2.1"))
	}
	changes := planCycle(t, reg, wanted...)
	before := fake.calls.Load()
	if err := reg.ApplyChanges(context.Background(), changes); err == nil {
		t.Fatal("refused creates succeeded")
	}
	if got := fake.calls.Load() - before; got != 6 {
		t.Errorf("%d requests for 5 refused names, want one each and one read", got)
	}
}

// Porkbun can refuse one ownership record for as long as it likes, for example
// because the zone is full. That must not stop anything else.
func TestRefusedOwnershipRecordBlocksNobodyElse(t *testing.T) {
	fake := newFakePorkbun()
	prov := newTestProvider(t, fake)
	reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov}, func(cfg *externaldns.Config) { cfg.TXTPrefix = "owner-" })
	if err := reconcile(t, reg, address(app, "192.0.2.1"), address("other.example.com", "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	// With an ownership record from before ExternalDNS v0.12, whose name has no
	// record type, ExternalDNS asks for one under the new name in every cycle.
	fake.removeByName("owner-a-app.example.com")
	fake.seed(porkbun.Record{Name: "owner-app.example.com", Type: "TXT", Content: ownedBy(isolationOwner), TTL: "600"})
	fake.failCreateType.Store("TXT")
	for cycle := range 2 {
		target := fmt.Sprintf("192.0.2.%d", 10+cycle)
		assertHeld(t, reconcile(t, reg, address(app, "192.0.2.1"), address("other.example.com", target)), app)
		assertContents(t, fake, "other.example.com", "A "+target)
		if err := prov.Ready(context.Background()); err != nil {
			t.Errorf("cycle %d: not ready: %v", cycle, err)
		}
	}
	assertContents(t, fake, app, "A 192.0.2.1")
}

func TestMaxDeletesCountsNamesThatDisappear(t *testing.T) {
	fake, prov, reg := isolated(t, func(cfg *Config) { cfg.MaxDeletes = 1 })
	names := []string{"a.example.com", "b.example.com", "c.example.com"}
	var both, ipv4 []*endpoint.Endpoint
	for _, name := range names {
		both = append(both, address(name, "192.0.2.1"), address(name, "2001:db8::1"))
		ipv4 = append(ipv4, address(name, "192.0.2.1"))
	}
	if err := reconcile(t, reg, both...); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, reg, ipv4...); err != nil {
		t.Fatalf("three names that keep their IPv4 address counted as removed: %v", err)
	}
	assertHeld(t, reconcile(t, reg, ipv4[0]), names[1:]...)
	assertFakeRecordTypes(t, fake, map[string]int{"A": 3, "TXT": 3})
	prov.maxDeletes = 2
	if err := reconcile(t, reg, ipv4[0]); err != nil {
		t.Fatal(err)
	}
	assertFakeRecordTypes(t, fake, map[string]int{"A": 1, "TXT": 1})
}

// ExternalDNS adds no ownership record to a create if there is one at that name,
// whoever wrote it. The new record would then belong to that owner.
func TestCreateDoesNotCountOnAnotherOwner(t *testing.T) {
	const similar = "external-dns-a.my" + app
	heritage := func(name, owner string) porkbun.Record {
		return porkbun.Record{Name: name, Type: "TXT", Content: ownedBy(owner), TTL: "600"}
	}
	encrypted := func(name string) porkbun.Record {
		value := endpoint.Labels{endpoint.OwnerLabelKey: isolationOwner}.Serialize(false, true, []byte(strings.Repeat("k", 32)))
		return porkbun.Record{Name: name, Type: "TXT", Content: value, TTL: "600"}
	}
	wildcard := address("*.example.com", "192.0.2.1")
	for _, tt := range []struct {
		title   string
		zone    []porkbun.Record
		desired *endpoint.Endpoint
		held    string // part of the reason, empty if the create goes ahead
	}{
		{"left by another owner", []porkbun.Record{heritage(appOwner, "old-cluster")}, nil, appOwner + ` (owner "old-cluster")`},
		{"left by another owner, beside other text", []porkbun.Record{heritage(appOwner, "old-cluster"), {Name: "_dmarc." + app, Type: "TXT", Content: "v=DMARC1; p=none", TTL: "600"}}, nil, appOwner},
		{"left by two owners", []porkbun.Record{heritage(appOwner, "old-cluster"), heritage(appOwner, isolationOwner)}, nil, appOwner},
		{"left by this owner", []porkbun.Record{heritage(appOwner, isolationOwner)}, nil, ""},
		{"left by this owner, beside a similar name of another", []porkbun.Record{heritage(appOwner, isolationOwner), heritage(similar, "old-cluster")}, nil, ""},
		{"left by this owner, encrypted", []porkbun.Record{encrypted(appOwner), heritage(similar, "old-cluster")}, nil, ""},
		{"for another type", []porkbun.Record{heritage("external-dns-cname."+app, "old-cluster")}, nil, ""},
		{"wildcard, left by another owner", []porkbun.Record{heritage("external-dns-a._wildcard.example.com", "old-cluster")}, wildcard, "external-dns-a._wildcard.example.com"},
		{"wildcard, left by this owner", []porkbun.Record{heritage("external-dns-a._wildcard.example.com", isolationOwner), heritage(appOwner, "old-cluster")}, wildcard, ""},
	} {
		t.Run(tt.title, func(t *testing.T) {
			fake := newFakePorkbun()
			fake.seed(tt.zone...)
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: newTestProvider(t, fake)}, func(cfg *externaldns.Config) {
				cfg.TXTEncryptEnabled = strings.Contains(tt.title, "encrypted")
				cfg.TXTEncryptAESKey = strings.Repeat("k", 32)
			})
			desired := tt.desired
			if desired == nil {
				desired = address(app, "192.0.2.1")
			}
			err := reconcile(t, reg, desired)
			if tt.held == "" {
				if err != nil {
					t.Fatal(err)
				}
				assertContents(t, fake, desired.DNSName, "A 192.0.2.1")
				return
			}
			assertHeld(t, err, desired.DNSName)
			if !strings.Contains(err.Error(), tt.held) || !strings.Contains(err.Error(), "old-cluster") {
				t.Errorf("reason = %v, want it to name %s", err, tt.held)
			}
			if len(fake.writes) != 0 {
				t.Errorf("writes = %v, want none", fake.writes)
			}
			// The person deletes what the message names.
			for _, r := range tt.zone {
				if strings.Contains(r.Content, "old-cluster") {
					fake.removeByName(r.Name)
				}
			}
			if err := reconcile(t, reg, desired); err != nil {
				t.Fatal(err)
			}
			assertContents(t, fake, desired.DNSName, "A 192.0.2.1")
		})
	}
}

// What counts is whether a name still has an address, or still exists at all.
func TestMaxDeletesLooksAtWhatIsLeft(t *testing.T) {
	text := func(name, value string) *endpoint.Endpoint {
		return endpoint.NewEndpoint(name, endpoint.RecordTypeTXT, value)
	}
	each := func(eps ...func(string) *endpoint.Endpoint) (all []*endpoint.Endpoint) {
		for _, name := range []string{"a.example.com", "b.example.com"} {
			for _, ep := range eps {
				all = append(all, ep(name))
			}
		}
		return all
	}
	ipv4 := func(name string) *endpoint.Endpoint { return address(name, "192.0.2.1") }
	old := func(name string) *endpoint.Endpoint { return text(name, "old") }
	changed := func(name string) *endpoint.Endpoint { return text(name, "new") }
	for _, tt := range []struct {
		title         string
		before, after []*endpoint.Endpoint
		held          bool
	}{
		{"address goes, text changes", each(ipv4, old), each(changed), true},
		{"address is replaced by text", each(ipv4), each(old), true},
		{"text goes, address stays", each(ipv4, old), each(ipv4), false},
		{"text was all there was", each(old), nil, true},
		{"text is replaced by an address", each(old), each(ipv4), false},
	} {
		t.Run(tt.title, func(t *testing.T) {
			_, prov, _ := isolated(t, func(cfg *Config) { cfg.MaxDeletes = 1 })
			types := []string{"A", "AAAA", "CNAME", "TXT"}
			reg := newTXTRegistry(t, upstreamProviderAdapter{provider: prov}, func(cfg *externaldns.Config) { cfg.ManagedDNSRecordTypes = types })
			cycle := func(desired []*endpoint.Endpoint) error {
				current, err := reg.Records(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				adjusted, err := reg.AdjustEndpoints(copyEndpoints(desired))
				if err != nil {
					t.Fatal(err)
				}
				return reg.ApplyChanges(context.Background(), (&plan.Plan{
					Current: current, Desired: adjusted, Policies: []plan.Policy{&plan.SyncPolicy{}}, ManagedRecords: types, OwnerID: isolationOwner,
				}).Calculate().Changes)
			}
			if err := cycle(tt.before); err != nil {
				t.Fatal(err)
			}
			if err := cycle(tt.after); (err != nil) != tt.held {
				t.Errorf("error = %v, want held = %t", err, tt.held)
			}
		})
	}
}

// ExternalDNS drops an endpoint of a type that it does not manage and then has
// nothing to change. The name still cannot be published, and someone should know.
func TestOnHoldCountsNamesWithoutAChange(t *testing.T) {
	fake, prov, reg := isolated(t)
	bad := endpoint.NewEndpoint(app, "DNAME", "host.example.net")
	if err := reconcile(t, reg, bad, address("fine.example.com", "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	if got := prov.OnHold(); got != 1 {
		t.Errorf("%d names on hold, want 1", got)
	}
	if got := prov.OnHold(HeldName{Name: app}, HeldName{Name: "other.example.com"}); got != 2 {
		t.Errorf("%d names on hold with those of a batch, want 2", got)
	}
	if err := reconcile(t, reg, address("fine.example.com", "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	if got := prov.OnHold(); got != 0 {
		t.Errorf("%d names on hold after the source was fixed, want none", got)
	}
	fake.failDeleteType.Store("TXT")
	assertHeld(t, reconcile(t, reg), "fine.example.com")
	if got := prov.OnHold(); got != 1 {
		t.Errorf("%d names on hold while one ownership record cannot be removed, want 1", got)
	}
}

// One Ingress can list thousands of names, more than fit into one cycle.
func TestObjectsTakeTurns(t *testing.T) {
	var batches []*nameBatch
	add := func(resource, name string) {
		ep := address(name, "192.0.2.1")
		ep.Labels[endpoint.ResourceLabelKey] = resource
		batches = append(batches, &nameBatch{name: name, changes: plan.Changes{Create: []*endpoint.Endpoint{ep}}})
	}
	for i := range 5 {
		add("ingress/greedy/all", fmt.Sprintf("n%d", i))
	}
	add("ingress/modest/shop", "shop")
	add("ingress/modest/shop", "cart")
	var order []string
	for _, batch := range takeTurns(batches) {
		order = append(order, batch.name)
	}
	if want := []string{"n0", "shop", "n1", "cart", "n2", "n3", "n4"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestWaitingForAnotherCallEndsWithTheDeadline(t *testing.T) {
	_, prov, _ := isolated(t)
	if !prov.operation.tryLock() {
		t.Fatal("the provider is busy")
	}
	defer prov.operation.unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := prov.ApplyChanges(ctx, &plan.Changes{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ApplyChanges = %v, want the deadline", err)
	}
	if _, err := prov.Records(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Records = %v, want the deadline", err)
	}
}

// With a long CACHE_TTL, readiness would otherwise report an outage an hour late.
func TestReadinessDoesNotTrustAnOldRead(t *testing.T) {
	fake, prov, _ := isolated(t, func(cfg *Config) { cfg.CacheTTL = time.Hour })
	if err := prov.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.failRetrieve.Store(true)
	if err := prov.Ready(context.Background()); err != nil {
		t.Fatalf("a read from a moment ago does not count: %v", err)
	}
	prov.cache.read = time.Now().Add(-readinessMaxAge)
	if err := prov.Ready(context.Background()); err == nil {
		t.Fatal("ready although the zone cannot be read")
	}
	if _, err := prov.Records(context.Background()); err != nil {
		t.Fatalf("Records no longer honors CACHE_TTL: %v", err)
	}
}

func TestOnceSetIsBounded(t *testing.T) {
	var logged onceSet
	if !logged.first("a") || logged.first("a") {
		t.Fatal("a key is not reported exactly once")
	}
	for i := range 5 * onceSetLimit {
		logged.first(fmt.Sprint(i))
	}
	if len(logged.seen) > onceSetLimit {
		t.Fatalf("remembers %d keys, limit is %d", len(logged.seen), onceSetLimit)
	}
}

// Whatever fails on the way, once Porkbun works again the zone must hold what
// the cluster wants, each record with its ownership record and nothing else,
// and records made by hand must be as they were.
func TestRandomFailuresEndInTheDesiredState(t *testing.T) {
	const histories, steps = 60, 8
	for seed := range int64(histories) {
		if problem := randomHistory(t, seed, steps); problem != "" {
			t.Fatalf("seed %d: %s", seed, problem)
		}
	}
}

func randomHistory(t *testing.T, seed int64, steps int) string {
	r := rand.New(rand.NewSource(seed))
	fake, prov, reg := isolated(t)
	prov.settleTime = time.Millisecond
	byHand := map[string]string{"hand0.example.com": "A 203.0.113.1", "hand1.example.com": "CNAME home.example.net"}
	for name, record := range byHand {
		recordType, content, _ := strings.Cut(record, " ")
		fake.seed(porkbun.Record{Name: name, Type: recordType, Content: content, TTL: "600"})
	}
	names := []string{"a.example.com", "b.example.com", "c.example.com", "hand0.example.com", "hand1.example.com"}
	wanted := map[string][]*endpoint.Endpoint{}
	desired := func() []*endpoint.Endpoint {
		var all []*endpoint.Endpoint
		for _, name := range names {
			all = append(all, wanted[name]...)
		}
		return all
	}

	for range steps {
		for _, name := range names {
			if r.Intn(3) != 0 {
				continue
			}
			first, second := fmt.Sprintf("192.0.2.%d", 1+r.Intn(3)), fmt.Sprintf("192.0.2.%d", 4+r.Intn(3))
			switch r.Intn(6) {
			case 0:
				wanted[name] = nil
			case 1:
				wanted[name] = []*endpoint.Endpoint{endpoint.NewEndpoint(name, endpoint.RecordTypeCNAME, "lb"+first[8:]+".example.net")}
			case 2:
				wanted[name] = []*endpoint.Endpoint{endpoint.NewEndpoint(name, endpoint.RecordTypeA, first, second)}
			case 3:
				wanted[name] = []*endpoint.Endpoint{address(name, first), address(name, "2001:db8::1")}
			default:
				wanted[name] = []*endpoint.Endpoint{address(name, first)}
			}
		}
		// From the nth write on: refuse one, fail one or all without a clear
		// answer, or lose the caller before or after it.
		ctx, cancel := context.WithCancel(context.Background())
		mode, nth, count := r.Intn(6), 1+r.Intn(8), 0
		fake.interceptWrite = func() (status int) {
			count++
			switch {
			case mode == 1 && count == nth:
				return http.StatusBadRequest
			case mode == 2 && count == nth, mode == 3 && count >= nth:
				return http.StatusServiceUnavailable
			case mode == 4 && count == nth:
				cancel()
			}
			return 0
		}
		if changes := planCycle(t, reg, desired()...); changes.HasChanges() {
			_ = reg.ApplyChanges(ctx, changes)
		}
		cancel()
	}

	fake.interceptWrite = nil
	var last error
	for range 4 {
		time.Sleep(2 * prov.settleTime)
		last = reconcile(t, reg, desired()...)
	}
	want := map[string]bool{}
	for _, ep := range desired() {
		if byHand[ep.DNSName] != "" {
			continue
		}
		for _, target := range ep.Targets {
			want[ep.DNSName+" "+ep.RecordType+" "+target] = true
		}
		want["external-dns-"+strings.ToLower(ep.RecordType)+"."+ep.DNSName+" TXT"] = true
	}
	for name, record := range byHand {
		want[name+" "+record] = true
	}
	got := map[string]bool{}
	for _, record := range fake.records {
		line := record.Name + " " + record.Type
		if record.Type != endpoint.RecordTypeTXT {
			line += " " + record.Content
		}
		got[line] = true
	}
	if reflect.DeepEqual(got, want) {
		return ""
	}
	var problems []string
	for line := range want {
		if !got[line] {
			problems = append(problems, "missing "+line)
		}
	}
	for line := range got {
		if !want[line] {
			problems = append(problems, "unexpected "+line)
		}
	}
	sort.Strings(problems)
	return fmt.Sprintf("%s (last error: %v)", strings.Join(problems, "; "), last)
}
