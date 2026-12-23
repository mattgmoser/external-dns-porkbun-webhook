package provider

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/external-dns/plan"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

// simOptions says which histories to make up. A chance is between 0 and 1.
type simOptions struct {
	clusters int
	shared   bool    // the clusters want the same names, instead of different ones
	names    int     // how many names
	types    bool    // MX, TXT and SRV records as well
	layouts  bool    // unusual names for the ownership records
	faults   float64 // chance for each request
	people   float64 // chance that someone does something, at each of three moments of a cycle
	invalid  float64 // chance that an endpoint cannot be published
	seeded   float64 // chance that the zone already has records made by hand
	left     float64 // chance that it has ownership records left over from a crash
	stops    float64 // chance that a Pod stops in the middle of a cycle
	kills    float64 // chance that it is killed there
	hurried  float64 // chance for a short deadline, and for a pause between read and write
	poison   bool    // writes about one of the names always fail
	limit    bool    // the zone is full
	deletes  bool    // MAX_DELETES is set
	zones    bool    // other zones and domain filters, with internationalized names
}

// simKinds are the kinds of histories. Two things are left out, because the README
// asks people not to do them or says that they are not noticed: two clusters that
// publish the same names while requests fail, and a person who changes a name while
// a batch is being written.
var simKinds = []struct {
	name    string
	options simOptions
}{
	{"nothing fails", simOptions{clusters: 1, names: 4, types: true, layouts: true, invalid: 0.1, seeded: 0.5}},
	{"requests fail", simOptions{clusters: 1, names: 4, types: true, layouts: true, invalid: 0.08, seeded: 0.3, faults: 0.13, hurried: 0.2}},
	{"Pods stop", simOptions{clusters: 1, names: 4, faults: 0.08, hurried: 0.2, stops: 0.3}},
	{"Pods are killed", simOptions{clusters: 1, names: 4, types: true, layouts: true, faults: 0.05, kills: 0.4}},
	{"leftovers", simOptions{clusters: 1, names: 4, types: true, layouts: true, invalid: 0.05, faults: 0.1, left: 0.9}},
	{"people", simOptions{clusters: 1, names: 3, types: true, layouts: true, seeded: 0.5, people: 0.25}},
	{"people while requests fail", simOptions{clusters: 1, names: 3, seeded: 0.5, people: 0.2, faults: 0.1, hurried: 0.1}},
	{"two clusters", simOptions{clusters: 2, names: 5, layouts: true, faults: 0.08}},
	{"two clusters with the same names", simOptions{clusters: 2, shared: true, names: 3, layouts: true}},
	{"one name always fails", simOptions{clusters: 1, names: 5, poison: true}},
	{"the zone is full", simOptions{clusters: 1, names: 5, faults: 0.05, limit: true}},
	{"deletions are limited", simOptions{clusters: 1, names: 6, types: true, invalid: 0.05, faults: 0.03, deletes: true}},
	{"other zones", simOptions{clusters: 1, names: 5, types: true, invalid: 0.05, seeded: 0.3, people: 0.05, faults: 0.05, zones: true}},
	{"everything", simOptions{clusters: 2, names: 5, types: true, layouts: true, invalid: 0.05, seeded: 0.3, people: 0.08, faults: 0.08, stops: 0.05, kills: 0.03, hurried: 0.1}},
}

// Names and ownership records that are easy to mistake for one another.
var (
	simNames = []string{
		"app.example.com", "a.example.com", "*.example.com", "example.com", "aaaa.example.com",
		"xn--bcher-kva.example.com", "*.w.example.com", "cname-x.example.com", "a-b.example.com",
	}
	simPrefixes = []string{"owner-", "%{record_type}-txt-", "a.", "aaa-%{record_type}.", "txt.", ""}
	simSuffixes = []string{"-owner", "-%{record_type}-txt", ".%{record_type}"}
)

// dice makes the choices for one history.
type dice struct{ *rand.Rand }

func (d dice) chance(p float64) bool { return d.Float64() < p }

func pick[T any](d dice, from ...T) T { return from[d.Intn(len(from))] }

// makeUp returns the history that belongs to a seed.
func makeUp(seed int64, o simOptions) history {
	d := dice{rand.New(rand.NewSource(seed))}
	h := history{seed: seed, domain: "example.com", names: slices.Clone(simNames)}
	d.Shuffle(len(h.names), func(i, j int) { h.names[i], h.names[j] = h.names[j], h.names[i] })
	h.names = h.names[:o.names]

	types := []string{"A", "AAAA", "CNAME"}
	if o.types && d.chance(0.5) {
		types = append(types, "MX", "TXT", "SRV")
	}
	for i := range o.clusters {
		c := simConfig{name: "cluster-" + string(rune('a'+i)), prefix: "external-dns-%{record_type}.", policy: &plan.SyncPolicy{}, recordTypes: types}
		if i > 0 {
			c.prefix = "second-%{record_type}."
			if d.chance(0.5) {
				c.prefix, c.suffix = h.clusters[0].prefix, h.clusters[0].suffix
			}
		} else if o.layouts && d.chance(0.8) {
			if c.prefix = pick(d, simPrefixes...); d.chance(0.3) {
				c.prefix, c.suffix = "", pick(d, simSuffixes...)
			}
		}
		if d.chance(0.2) {
			c.policy = &plan.UpsertOnlyPolicy{}
		}
		if o.deletes {
			c.maxDeletes = 1 + d.Intn(2)
		}
		c.encrypt = o.layouts && d.chance(0.15)
		c.cacheTTL = pick(d, 0, 30*time.Second, time.Minute)
		h.clusters = append(h.clusters, c)
	}
	// wants reports whether a cluster may want a name.
	wants := func(cluster, name int) bool {
		c := h.clusters[cluster]
		// Other layouts put the ownership record of the bare domain outside the zone.
		inZone := strings.HasSuffix(c.prefix, "%{record_type}.") && c.suffix == ""
		if h.names[name] == h.domain && !inZone {
			return false
		}
		return o.shared || name%o.clusters == cluster
	}

	startWith := func(name, recType, content string) {
		rec := porkbun.Record{Name: name, Type: recType, Content: content, TTL: "600"}
		if recType == "MX" {
			rec.Prio = "10"
		}
		if !slices.ContainsFunc(h.seeded, func(r porkbun.Record) bool {
			return r.Name == name && (r.Type == recType || r.Type == "CNAME" || recType == "CNAME")
		}) {
			h.seeded = append(h.seeded, rec)
		}
	}
	if d.chance(o.seeded) {
		for range 1 + d.Intn(3) {
			name := pick(d, append([]string{"hand.example.com", "other.example.com"}, h.names...)...)
			byHand := pick(d, [2]string{"A", "203.0.113.1"}, [2]string{"AAAA", "2001:db8:ffff::1"}, [2]string{"TXT", "proof=1"},
				[2]string{"MX", "mail.example.net"}, [2]string{"CNAME", "home.example.net"},
				[2]string{"OPENPGPKEY", "a2V5"},                                       // a type that the provider does not manage
				[2]string{"CAA", "0 issue letsencrypt.org; validationmethods=dns-01"}) // a value that it cannot read
			startWith(name, byHand[0], byHand[1])
		}
	}
	if d.chance(o.left) {
		c := &simCluster{simConfig: h.clusters[0]}
		for i, name := range h.names {
			for _, recType := range types {
				if wants(0, i) && !c.encrypt && d.chance(0.15) {
					startWith(c.ownershipName(name, recType), "TXT", simHeritage(c.name, ""))
				}
			}
		}
	}
	if o.poison {
		h.poison = map[string]simFault{pick(d, h.names...): d.fault(false)}
	}
	if o.limit {
		h.limit = 3 + d.Intn(8)
	}

	for i := range 8 * o.clusters {
		s := simStep{cluster: i % o.clusters, wishes: map[string][]simWish{}, gap: time.Minute / time.Duration(o.clusters)}
		if d.chance(0.2) {
			s.cluster = d.Intn(o.clusters)
			s.gap = time.Duration(1+d.Intn(100)) * time.Second
		}
		for n, name := range h.names {
			if wants(s.cluster, n) && (i < o.clusters || d.chance(0.45)) {
				s.wishes[name] = d.wishes(name, types, o)
			}
		}
		s.readFaults, s.writeFaults = d.faults(o.faults/3, 8), d.faults(o.faults, 16)
		s.before, s.between, s.after = d.acts(h, o), d.acts(h, o), d.acts(h, o)
		s.probes = d.chance(0.3)
		if d.chance(o.hurried) {
			s.deadline = time.Duration(1+d.Intn(40)) * time.Second
		}
		if d.chance(o.hurried) {
			s.pause = time.Duration(d.Intn(90)) * time.Second
		}
		if d.chance(o.kills) {
			s.killAt = 2 + d.Intn(9)
		} else if d.chance(o.stops) {
			s.stopAt = 1 + d.Intn(10)
		}
		s.restart = o.stops+o.kills > 0 && d.chance(0.05)
		h.steps = append(h.steps, s)
	}
	if o.zones {
		return h.moved(pick(d, [2]string{"xn--bcher-kva.example", "xn--bcher-kva.example"}, [2]string{"xn--bcher-kva.example", "apps.xn--bcher-kva.example"}, [2]string{"example.org", "apps.example.org"}))
	}
	return h
}

func (d dice) ipv4() string { return fmt.Sprintf("192.0.2.%d", 1+d.Intn(5)) }
func (d dice) ipv6() string { return fmt.Sprintf("2001:db8::%d", 1+d.Intn(3)) }
func (d dice) lb() string   { return fmt.Sprintf("lb%d.example.net", 1+d.Intn(3)) }

// wishes returns what a cluster wants at a name, or nothing.
func (d dice) wishes(name string, types []string, o simOptions) []simWish {
	var out []simWish
	want := func(recType string, targets ...string) {
		out = append(out, simWish{recType: recType, targets: targets})
	}
	switch d.Intn(12) {
	case 0, 1:
		return nil
	case 2, 3, 4:
		want("A", d.ipv4())
	case 5:
		first := 1 + d.Intn(4)
		want("A", fmt.Sprintf("192.0.2.%d", first), fmt.Sprintf("192.0.2.%d", first+1+d.Intn(2)))
	case 6, 7:
		want("A", d.ipv4())
		want("AAAA", d.ipv6())
	case 8:
		want("AAAA", d.ipv6())
	case 9, 10:
		want("CNAME", d.lb())
	case 11:
		want("CNAME", d.lb())
		out[0].alias = true
	}
	if slices.Contains(types, "MX") && d.chance(0.3) {
		extra := pick(d, [2]string{"MX", "%d mail1.example.net"}, [2]string{"TXT", "text=%d"}, [2]string{"SRV", "%d 5 5060 sip.example.net."})
		want(extra[0], fmt.Sprintf(extra[1], 10*(1+d.Intn(2))))
	}
	if d.chance(o.invalid) {
		switch d.Intn(4) {
		case 0:
			out = []simWish{{recType: "CNAME", targets: []string{"lb1.example.net", "lb2.example.net"}}}
		case 1:
			out = []simWish{{recType: "A", targets: []string{d.ipv4()}, setID: "weighted"}}
		case 2:
			out = []simWish{{recType: "DNAME", targets: []string{"d.example.net"}}}
		case 3:
			out[0].targets = []string{"bad target"}
		}
	}
	for i := range out {
		if d.chance(0.1) {
			out[i].ttl = pick(d, int64(300), 900, 3600)
		}
		if d.chance(0.2) {
			out[i].resource = pick(d, "ingress/default/one", "ingress/default/two")
		}
		if d.chance(0.15) {
			out[i].spelled = pick(d, strings.ToUpper(name[:4])+name[4:], name+".", " "+name+" ")
			if o.zones && strings.HasPrefix(name, "xn--bcher") {
				out[i].spelled = pick(d, "bücher.example.com", "BÜCHER.example.com.", " Bücher.example.com")
			}
		}
	}
	return out
}

func (d dice) fault(throttled bool) simFault {
	kinds := []string{
		faultRefused, faultErrorBefore, faultErrorAfter, faultSilentBefore, faultSilentAfter,
		faultSilentLate, faultResetBefore, faultResetAfter, faultEmptyBefore, faultEmptyAfter,
	}
	if throttled {
		kinds = append(kinds, faultThrottled)
	}
	f := simFault{kind: pick(d, kinds...)}
	switch f.kind {
	case faultThrottled:
		f.delay = pick(d, time.Second, 5*time.Second, 30*time.Second, 400*time.Second)
	case faultSilentLate:
		f.delay = time.Second + time.Duration(d.Int63n(int64(time.Minute)))
	}
	return f
}

// faults spreads faults over the first requests of a phase.
func (d dice) faults(p float64, upTo int) map[int]simFault {
	faults := map[int]simFault{}
	if p == 0 || d.chance(0.3) {
		return faults
	}
	for n := 1; n <= upTo; n++ {
		if d.chance(p) {
			faults[n] = d.fault(true)
			if d.chance(0.4) { // and so do both retries
				faults[n+1], faults[n+2] = faults[n], faults[n]
			}
		}
	}
	if d.chance(0.05) { // an outage
		for n := 1 + d.Intn(6); n < 60; n++ {
			faults[n] = simFault{kind: pick(d, faultErrorBefore, faultSilentBefore, faultResetBefore)}
		}
	}
	return faults
}

func (d dice) acts(h history, o simOptions) []simAct {
	if !d.chance(o.people) {
		return nil
	}
	act := simAct{
		kind: pick(d, actAdd, actAdd, actAdd, actDelete, actEdit, actDisown, actHand, actClaim, actComment),
		name: pick(d, h.names...), recType: pick(d, "A", "A", "AAAA", "CNAME"), cluster: d.Intn(o.clusters),
	}
	switch act.recType { // often the very content that the cluster wants, too
	case "A":
		act.content = pick(d, "203.0.113.1", "203.0.113.2", d.ipv4())
	case "AAAA":
		act.content = pick(d, "2001:db8:ffff::1", d.ipv6())
	case "CNAME":
		act.content = pick(d, "home.example.net", d.lb())
	}
	switch act.kind {
	case actAdd:
		if d.chance(0.3) {
			act.recType, act.content = "TXT", "proof=1"
		}
	case actClaim:
		act.content = pick(d, "one", "two")
	case actComment:
		act.content = pick(d, "a-verification=1", "~verification=1")
		if slices.ContainsFunc(h.clusters, func(c simConfig) bool { return c.encrypt }) {
			// ExternalDNS reads only the first of several texts. If that is not the
			// encrypted owner, it takes the record for someone else's. The README
			// describes this, so it is not played.
			act.content = "~verification=1"
		}
	}
	return []simAct{act}
}

// moved puts a history made for example.com into another zone, below one of its names.
func (h history) moved(to [2]string) history {
	rename := func(name string) string {
		at := strings.Index(strings.ToLower(name), "example.com")
		if at < 0 {
			return name
		}
		return name[:at] + to[1] + name[at+len("example.com"):]
	}
	h.domain = to[0]
	for i := range h.clusters {
		h.clusters[i].filter = []string{to[1]}
	}
	for i := range h.names {
		h.names[i] = rename(h.names[i])
	}
	for i := range h.seeded {
		h.seeded[i].Name = rename(h.seeded[i].Name)
	}
	for i, s := range h.steps {
		wishes := map[string][]simWish{}
		for name, wanted := range s.wishes {
			for j := range wanted {
				wanted[j].spelled = rename(wanted[j].spelled)
			}
			wishes[rename(name)] = wanted
		}
		h.steps[i].wishes = wishes
		for _, acts := range [][]simAct{s.before, s.between, s.after} {
			for j := range acts {
				acts[j].name = rename(acts[j].name)
			}
		}
	}
	return h
}
