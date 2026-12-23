package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/pkg/apis/externaldns"
	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/registry"
	"sigs.k8s.io/external-dns/registry/mapper"
	txtregistry "sigs.k8s.io/external-dns/registry/txt"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

// simWish is one endpoint that a cluster asks for.
type simWish struct {
	recType  string
	targets  []string
	ttl      int64
	alias    bool
	resource string
	spelled  string // how the source writes the name, if not in its plain form
	setID    string // makes the endpoint one that cannot be published
}

func (w simWish) String() string {
	text := w.recType + " " + strings.Join(w.targets, ",")
	return text + simList(" ", "ttl=", w.ttl, "alias=", w.alias, "of=", w.resource, "spelled=", w.spelled, "set=", w.setID)
}

// simList names the values that are not empty, each after its label.
func simList(separator string, labelsAndValues ...any) string {
	var b strings.Builder
	for i := 0; i < len(labelsAndValues); i += 2 {
		if text := fmt.Sprint(labelsAndValues[i+1]); !slices.Contains([]string{"", "0", "0s", "false", "[]", "map[]"}, text) {
			fmt.Fprint(&b, separator, labelsAndValues[i], text)
		}
	}
	return b.String()
}

// publishable reports whether the provider can write the endpoint. If it cannot,
// it has to leave the name alone.
func (w simWish) publishable() bool {
	switch {
	case w.setID != "", !managedType(w.recType), !isASCII(w.spelled),
		w.recType == "CNAME" && len(w.targets) > 1, strings.HasPrefix(w.targets[0], "bad "):
		return false
	}
	return true
}

// simConfig is how ExternalDNS and the webhook are set up in one cluster.
type simConfig struct {
	name           string
	prefix, suffix string // of the ownership records
	policy         plan.Policy
	recordTypes    []string
	filter         []string
	cacheTTL       time.Duration
	encrypt        bool
	maxDeletes     int
}

const (
	simWildcard = "_wildcard"
	simKey      = "kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk"
)

// simCluster runs ExternalDNS's planner and TXT registry with this provider.
type simCluster struct {
	simConfig
	zone      *simZone
	names     []string             // that it may ever want
	ownership map[string]recordSet // which records an ownership record of that name protects
	wishes    map[string][]simWish
	provider  *Provider
	registry  registry.Registry
	process   int // counts restarts
	cycles    int
	order     *rand.Rand
	lastErr   error

	// About the current cycle, for the checks in simZone.changed.
	keeps   map[string]bool // names at which the plan creates or updates an address
	invalid map[string]bool // names with an endpoint that cannot be published
	removed map[string]bool // names that lost their last address
	// The cycle in which a name was last changed, and the number of changes.
	lastChange map[string]int
	changes    int

	requests int // in the current phase of the cycle
	faults   map[int]simFault
	stopAt   int // the Pod is asked to stop before this request
	killAt   int // the process dies instead of sending this request
	stop     context.CancelFunc
	stopped  bool
	killed   bool
}

func (z *simZone) newCluster(cfg simConfig, names []string, seed int64) *simCluster {
	c := &simCluster{
		simConfig: cfg, zone: z, names: names, ownership: map[string]recordSet{},
		wishes: map[string][]simWish{}, lastChange: map[string]int{}, order: rand.New(rand.NewSource(seed)),
	}
	for _, name := range names {
		for _, recType := range cfg.recordTypes {
			c.ownership[c.ownershipName(name, recType)] = recordSet{name, recType}
		}
	}
	z.clusters = append(z.clusters, c)
	c.restart()
	return c
}

// restart starts a new process, which remembers nothing.
func (c *simCluster) restart() {
	c.process++
	cfg := Config{APIKey: c.name, SecretAPIKey: "secret", Domain: c.zone.domain, CacheTTL: c.cacheTTL, MaxDeletes: c.maxDeletes}
	if len(c.filter) > 0 {
		cfg.DomainFilter = endpoint.NewDomainFilter(c.filter)
	}
	prov, err := New(cfg)
	if err != nil {
		panic(err)
	}
	prov.client = porkbun.New(c.name, "secret",
		porkbun.WithBaseURL("http://porkbun.invalid"),
		porkbun.WithHTTPClient(&http.Client{Transport: simTransport{c.zone, c}, Timeout: 10 * time.Second}))
	reg, err := txtregistry.New(&externaldns.Config{
		TXTOwnerID: c.name, TXTPrefix: c.prefix, TXTSuffix: c.suffix, TXTWildcardReplacement: simWildcard,
		ManagedDNSRecordTypes: c.recordTypes, TXTEncryptEnabled: c.encrypt, TXTEncryptAESKey: map[bool]string{true: simKey}[c.encrypt],
	}, simWire{prov})
	if err != nil {
		panic(err)
	}
	c.provider, c.registry = prov, reg
}

func (c *simCluster) ownershipName(name, recType string) string {
	return mapper.NewAffixNameMapper(c.prefix, c.suffix, simWildcard).ToTXTName(name, viewType(recType))
}

// hostOf returns the name that a record belongs to, be it an ownership record.
func (c *simCluster) hostOf(name string) string {
	if set, ok := c.ownership[name]; ok {
		return set.name
	}
	return name
}

// ownerOf reads an ownership value as this cluster's registry does.
func (c *simCluster) ownerOf(value string) string {
	var key []byte
	if c.encrypt {
		key = []byte(simKey)
	}
	labels, err := endpoint.NewLabelsFromString(value, key)
	if err != nil {
		return ""
	}
	return labels[endpoint.OwnerLabelKey]
}

// ownershipOf returns the ownership records of a set: those that name this
// cluster, and those that name another owner.
func (c *simCluster) ownershipOf(name, recType string) (own, foreign []*simRecord) {
	for _, r := range c.zone.set(c.ownershipName(name, recType), "TXT") {
		switch c.ownerOf(r.Content) {
		case c.name:
			own = append(own, r)
		case "":
		default:
			foreign = append(foreign, r)
		}
	}
	return own, foreign
}

// openOwnership returns the names of the ownership records that the provider has
// yet to settle.
func (c *simCluster) openOwnership() []string {
	var names []string
	for _, open := range c.provider.unsettled {
		for _, claim := range open.claims {
			names = append(names, claim.ownership.DNSName)
		}
	}
	return names
}

// begin starts a phase of a cycle, in which requests are counted from one. The
// last three arguments are for a Pod that stops in the middle of it.
func (c *simCluster) begin(faults map[int]simFault, stopAt, killAt int, stop context.CancelFunc) {
	c.requests, c.faults, c.stopAt, c.killAt, c.stop = 0, faults, stopAt, killAt, stop
}

func (c *simCluster) nextRequest() (int, simFault, error) {
	c.requests++
	if c.requests == c.stopAt || c.requests == c.killAt {
		c.stopped, c.killed = true, c.requests == c.killAt
		c.zone.logf("%s: the Pod is %s", c.name, map[bool]string{false: "asked to stop", true: "killed"}[c.killed])
		c.stop()
	}
	if c.killed {
		return 0, simFault{}, errors.New("this process does not exist any more")
	}
	return c.requests, c.faults[c.requests], nil
}

func (c *simCluster) endpoints() []*endpoint.Endpoint {
	var eps []*endpoint.Endpoint
	for _, name := range c.names {
		for _, w := range c.wishes[name] {
			ep := &endpoint.Endpoint{
				DNSName: w.spelled, RecordType: w.recType, Targets: append(endpoint.Targets{}, w.targets...),
				RecordTTL: endpoint.TTL(w.ttl), SetIdentifier: w.setID, Labels: endpoint.Labels{endpoint.ResourceLabelKey: w.resource},
			}
			if ep.DNSName == "" {
				ep.DNSName = name
			}
			if w.alias {
				ep.SetProviderSpecificProperty(providerSpecificAlias, "true")
			}
			eps = append(eps, ep)
		}
	}
	return eps
}

// plan calculates the changes, as ExternalDNS does after it has read the zone.
func (c *simCluster) plan(current []*endpoint.Endpoint) (*plan.Changes, error) {
	for name, wishes := range c.wishes {
		for _, w := range wishes {
			c.invalid[name] = c.invalid[name] || !w.publishable()
		}
	}
	desired, err := c.registry.AdjustEndpoints(c.endpoints())
	if err != nil {
		return nil, err
	}
	changes := (&plan.Plan{
		Current: current, Desired: desired, Policies: []plan.Policy{c.policy}, ManagedRecords: c.recordTypes,
		DomainFilter: endpoint.MatchAllDomainFilters{c.registry.GetDomainFilter()}, OwnerID: c.name,
	}).Calculate().Changes
	// The planner goes through maps, so its order is random. This one can be repeated.
	c.shuffle(changes.Create, nil)
	c.shuffle(changes.Delete, nil)
	c.shuffle(changes.UpdateNew, changes.UpdateOld)
	for _, eps := range [][]*endpoint.Endpoint{changes.Create, changes.UpdateNew} {
		for _, ep := range eps {
			if isAddress(ep.RecordType) {
				c.keeps[canonicalDNSName(ep.DNSName)] = true
			}
		}
	}
	return changes, nil
}

func (c *simCluster) shuffle(eps, pairs []*endpoint.Endpoint) {
	order := func(i, j int) bool { return eps[i].DNSName+eps[i].RecordType < eps[j].DNSName+eps[j].RecordType }
	swap := func(i, j int) {
		eps[i], eps[j] = eps[j], eps[i]
		if pairs != nil {
			pairs[i], pairs[j] = pairs[j], pairs[i]
		}
	}
	for i := range eps { // sort, keeping pairs together
		for j := i; j > 0 && order(j, j-1); j-- {
			swap(j, j-1)
		}
	}
	c.order.Shuffle(len(eps), swap)
}

func describePlan(changes *plan.Changes) string {
	var parts []string
	add := func(verb string, eps []*endpoint.Endpoint) {
		for _, ep := range eps {
			parts = append(parts, fmt.Sprintf("%s %s %s %s", verb, ep.DNSName, ep.RecordType, strings.Join(ep.Targets, ",")))
		}
	}
	add("delete", changes.Delete)
	add("create", changes.Create)
	add("update", changes.UpdateNew)
	return strings.Join(parts, "; ")
}

// simWire passes everything between ExternalDNS and the provider through JSON, as
// the webhook does, and leaves out the names that the webhook drops.
type simWire struct{ provider *Provider }

func throughJSON[T any](in T) T {
	var out T
	text, err := json.Marshal(in)
	if err == nil {
		err = json.Unmarshal(text, &out)
	}
	if err != nil {
		panic(err)
	}
	return out
}

func (w simWire) Records(ctx context.Context) ([]*endpoint.Endpoint, error) {
	eps, err := w.provider.Records(ctx)
	return throughJSON(eps), err
}

func (w simWire) ApplyChanges(ctx context.Context, changes *plan.Changes) error {
	return w.provider.ApplyChanges(ctx, throughJSON(changes))
}

func (w simWire) AdjustEndpoints(eps []*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	managed := []*endpoint.Endpoint{}
	for _, ep := range throughJSON(eps) {
		if w.provider.Manages(ep.DNSName) {
			managed = append(managed, ep)
		}
	}
	adjusted, err := w.provider.AdjustEndpoints(managed)
	return throughJSON(adjusted), err
}

func (w simWire) GetDomainFilter() endpoint.DomainFilterInterface {
	filter := &endpoint.DomainFilter{}
	text, err := json.Marshal(w.provider.GetDomainFilter())
	if err == nil {
		err = json.Unmarshal(text, filter)
	}
	if err != nil {
		panic(err)
	}
	return filter
}
