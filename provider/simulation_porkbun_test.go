package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

// simFault is what happens to one request.
type simFault struct {
	kind  string
	delay time.Duration // until a late effect, or what Retry-After asks for
}

const (
	faultRefused      = "a refusal"
	faultErrorBefore  = "503 without effect"
	faultErrorAfter   = "503 after the effect"
	faultSilentBefore = "no answer, no effect"
	faultSilentAfter  = "no answer after the effect"
	faultSilentLate   = "no answer, effect later"
	faultResetBefore  = "a reset without effect"
	faultResetAfter   = "a reset after the effect"
	faultEmptyBefore  = "an empty reply without effect"
	faultEmptyAfter   = "an empty reply after the effect"
	faultThrottled    = "429"
)

func (f simFault) String() string {
	if f.delay == 0 {
		return f.kind
	}
	return fmt.Sprintf("%s (%s)", f.kind, f.delay.Round(time.Second))
}

// simLatency is how long Porkbun takes to answer.
const simLatency = 150 * time.Millisecond

// simZone is a zone at Porkbun. It is strict: it follows the documented rules, and
// those that are only known from the live service.
type simZone struct {
	// mu guards the zone and the state of every cluster. The simulation always holds
	// it, except while a request is under way or time passes; see outside.
	mu      sync.Mutex
	domain  string
	limit   int                 // most records the zone may hold, or 0
	poison  map[string]simFault // what every write about a name meets
	records map[string]*simRecord
	lastID  int
	answers map[string]*simAnswer // by idempotency key
	pending int                   // requests that have yet to take effect
	touched map[string]time.Time  // when a person last changed a name, or its ownership record
	unclear map[string]bool       // names about which nothing can be said any more

	clusters []*simCluster
	start    time.Time
	log      []string
	problems []string
}

type simRecord struct {
	porkbun.Record
	by string // the cluster that made it, or byHand
	// adoptable names the clusters that take a hand-made record for their own,
	// because it joined a set that already had their ownership record.
	adoptable map[string]bool
}

const byHand = "a person"

type simAnswer struct {
	done    bool
	status  int
	payload map[string]any
}

// simWrite is a request that changes the zone.
type simWrite struct {
	kind, id string
	body     map[string]string
	cluster  *simCluster
	cycle    int
	process  int
	sent     time.Time
}

func newSimZone(domain string) *simZone {
	return &simZone{
		domain: domain, records: map[string]*simRecord{}, answers: map[string]*simAnswer{},
		touched: map[string]time.Time{}, unclear: map[string]bool{}, start: time.Now(),
	}
}

func (z *simZone) logf(format string, args ...any) {
	z.log = append(z.log, fmt.Sprintf("%7.1fs  ", time.Since(z.start).Seconds())+fmt.Sprintf(format, args...))
}

func (z *simZone) problem(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	z.problems = append(z.problems, text)
	z.logf("PROBLEM: %s", text)
}

func (r *simRecord) String() string {
	return fmt.Sprintf("#%s %s %s %s (ttl %s, by %s)", r.ID, r.Name, r.Type, r.Content, r.TTL, r.by)
}

// viewType is the record type that ExternalDNS sees.
func viewType(recType string) string {
	if recType == "ALIAS" {
		return "CNAME"
	}
	return recType
}

// sorted returns the records of the zone in a fixed order.
func (z *simZone) sorted() []*simRecord {
	records := make([]*simRecord, 0, len(z.records))
	for _, r := range z.records {
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].String() < records[j].String() })
	return records
}

// set returns the records that ExternalDNS sees as one.
func (z *simZone) set(name, recType string) []*simRecord {
	var set []*simRecord
	for _, r := range z.sorted() {
		if r.Name == name && viewType(r.Type) == viewType(recType) {
			set = append(set, r)
		}
	}
	return set
}

func (z *simZone) addresses(name string) int {
	return len(z.set(name, "A")) + len(z.set(name, "AAAA")) + len(z.set(name, "CNAME"))
}

// refusal returns the code with which Porkbun refuses a record, or nothing.
func (z *simZone) refusal(rec porkbun.Record) string {
	if ttl, err := strconv.Atoi(rec.TTL); rec.Content == "" || rec.Type == "" || err != nil || ttl < 600 {
		return "INVALID_RECORD"
	}
	besideAlias := map[string]bool{"A": true, "AAAA": true, "ALIAS": true}
	code := ""
	for id, other := range z.records {
		switch {
		case id == rec.ID || other.Name != rec.Name:
		case other.Type == rec.Type && other.Content == rec.Content && other.Prio == rec.Prio:
			return "DUPLICATE_RECORD"
		case other.Type == "CNAME" || rec.Type == "CNAME",
			// Not documented, but seen on the live service.
			other.Type == "ALIAS" && besideAlias[rec.Type], rec.Type == "ALIAS" && besideAlias[other.Type]:
			code = "RECORD_CONFLICT"
		}
	}
	return code
}

func (z *simZone) add(rec porkbun.Record, by string) *simRecord {
	z.lastID++
	rec.ID = strconv.Itoa(z.lastID)
	r := &simRecord{Record: rec, by: by, adoptable: map[string]bool{}}
	z.records[rec.ID] = r
	return r
}

func failure(status int, code string) (int, map[string]any) {
	return status, map[string]any{"status": "ERROR", "code": code, "message": "the simulation says no"}
}

// outside runs something that sends requests or lets time pass.
func (z *simZone) outside(do func()) {
	z.mu.Unlock()
	defer z.mu.Lock()
	do()
}

// carryOut applies a write to the zone.
func (z *simZone) carryOut(w simWrite) (int, map[string]any) {
	name := strings.TrimPrefix(strings.ToLower(w.body["name"])+"."+z.domain, ".")
	if w.kind == "create" {
		rec := porkbun.Record{Name: name, Type: w.body["type"], Content: w.body["content"], TTL: w.body["ttl"], Prio: w.body["prio"]}
		if code := z.refusal(rec); code != "" {
			return failure(400, code)
		}
		if z.limit > 0 && len(z.records) >= z.limit {
			return failure(400, "ZONE_RECORD_LIMIT")
		}
		addresses := z.addresses(name)
		r := z.add(rec, w.cluster.name)
		z.logf("%s: created %s", w.cluster.name, r)
		z.changed(w, nil, name, addresses)
		return 200, map[string]any{"status": "SUCCESS", "id": z.lastID}
	}

	old, found := z.records[w.id]
	if !found {
		return failure(400, "INVALID_RECORD_ID")
	}
	addresses := z.addresses(old.Name)
	if w.kind == "delete" {
		delete(z.records, w.id)
		z.logf("%s: deleted %s", w.cluster.name, old)
		z.changed(w, old, old.Name, addresses)
		return 200, map[string]any{"status": "SUCCESS"}
	}
	r := *old
	for field, value := range map[*string]string{&r.Type: w.body["type"], &r.Content: w.body["content"], &r.TTL: w.body["ttl"], &r.Prio: w.body["prio"]} {
		if value != "" { // what is left out keeps its value
			*field = value
		}
	}
	if name != old.Name {
		z.problem("%s moves %s to %s", w.cluster.name, old, name)
	}
	if code := z.refusal(r.Record); code != "" {
		return failure(400, code)
	}
	z.records[w.id] = &r
	z.logf("%s: edited %s to %s %s, ttl %s", w.cluster.name, old, r.Type, r.Content, r.TTL)
	z.changed(w, old, old.Name, addresses)
	return 200, map[string]any{"status": "SUCCESS"}
}

// changed checks what must hold at any time, right after a write.
func (z *simZone) changed(w simWrite, old *simRecord, name string, addresses int) {
	c := w.cluster
	c.changes++
	host := c.hostOf(name)
	if w.cycle < c.lastChange[host] {
		// Accepted after a restart: writes without an answer are only remembered in
		// memory, so the new process cannot wait for them.
		if w.process == c.process {
			z.problem("%s changed %s again before the outcome of cycle %d was clear", c.name, host, w.cycle)
		}
		z.unclear[host] = true
		return
	}
	c.lastChange[host] = w.cycle

	// Accepted: a request can take effect after a person has changed the same name.
	// Porkbun has no conditional writes, so no client can prevent that. If it puts a
	// record beside one of that person, ExternalDNS takes both for its own, and if
	// that person has deleted the ownership record, it takes neither.
	_, isOwnership := c.ownership[name]
	if z.touched[name].After(w.sent) {
		if w.kind != "delete" && !isOwnership {
			own, _ := c.ownershipOf(name, w.body["type"])
			for _, r := range z.set(name, w.body["type"]) {
				if r.adoptable[c.name] = len(own) > 0; len(own) == 0 {
					r.by = byHand
				}
			}
		}
		return
	}
	if old != nil && old.by != c.name && !old.adoptable[c.name] {
		z.problem("%s changed a record that is not its own: %s", c.name, old)
	}
	if w.cycle != c.cycles {
		return
	}
	if gone := addresses > 0 && z.addresses(name) == 0; gone && c.keeps[name] {
		z.problem("%s left %s without an address while it was only changing it", c.name, name)
	} else if gone && c.maxDeletes > 0 {
		c.removed[name] = true
		if len(c.removed) > c.maxDeletes {
			z.problem("%s removed more than %d names in one cycle: %v", c.name, c.maxDeletes, sortedMapKeys(c.removed))
		}
	}
	// Removing an ownership record that has lost its record is fine at any time.
	set := c.ownership[name]
	lone := isOwnership && len(z.set(set.name, set.recType)) == 0
	if c.invalid[host] && !lone {
		z.problem("%s touched %s, which has an endpoint that cannot be published", c.name, host)
	}
}

// simTransport is the network between one cluster and Porkbun.
type simTransport struct {
	zone    *simZone
	cluster *simCluster
}

func (tr simTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	z, c := tr.zone, tr.cluster
	body := map[string]string{}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	reply := func(status int, payload map[string]any) (*http.Response, error) {
		text, err := json.Marshal(payload)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(text))), Request: req, ProtoMajor: 1, ProtoMinor: 1}, err
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	sent := time.Now()
	n, fault, err := c.nextRequest()
	if err != nil {
		return nil, err
	}
	z.outside(func() {
		select {
		case <-req.Context().Done():
			err = req.Context().Err()
		case <-time.After(simLatency):
		}
	})
	if err != nil {
		return nil, err
	}
	silence := func() (*http.Response, error) {
		z.outside(func() { <-req.Context().Done() })
		return nil, req.Context().Err()
	}
	// The path is /dns/<operation>/<zone>[/<record ID>].
	path := append(strings.Split(strings.Trim(req.URL.Path, "/"), "/"), "")
	write := simWrite{kind: path[1], id: path[3], body: body, cluster: c, cycle: c.cycles, process: c.process, sent: sent}
	if write.kind != "retrieve" && len(z.poison) > 0 {
		name := body["name"] + "." + z.domain
		if r, found := z.records[write.id]; found {
			name = r.Name
		}
		if poison, found := z.poison[c.hostOf(name)]; found {
			fault = poison
		}
	}
	if fault.kind != "" {
		z.logf("%s: request %d of this phase (%s) meets %s", c.name, n, strings.Join([]string{write.kind, write.id, body["name"], body["type"], body["content"]}, " "), fault)
	}

	// carryOut also remembers the answer, for a retry with the same key.
	key := req.Header.Get("Idempotency-Key")
	carryOut := func() (*http.Response, error) {
		if write.kind == "retrieve" {
			records := []porkbun.Record{}
			for _, r := range z.sorted() {
				records = append(records, r.Record)
			}
			return reply(200, map[string]any{"status": "SUCCESS", "records": records})
		}
		answer := z.answers[key]
		if answer == nil {
			answer = &simAnswer{done: true}
			answer.status, answer.payload = z.carryOut(write)
			z.answers[key] = answer
			if answer.status != 200 {
				z.logf("%s: %s %s refused: %v", c.name, body["name"], body["type"], answer.payload["code"])
			}
		}
		return reply(answer.status, answer.payload)
	}
	if answer := z.answers[key]; answer != nil && !answer.done {
		return reply(failure(409, "IDEMPOTENCY_KEY_IN_USE"))
	}

	switch fault.kind {
	case "":
		return carryOut()
	case faultRefused:
		if write.kind == "retrieve" {
			return reply(failure(503, ""))
		}
		if z.answers[key] == nil {
			answer := &simAnswer{done: true}
			answer.status, answer.payload = failure(400, "SOMETHING_ELSE")
			z.answers[key] = answer
		}
		return carryOut()
	case faultThrottled:
		status, payload := failure(429, "RATE_LIMIT_EXCEEDED")
		resp, err := reply(status, payload)
		resp.Header.Set("Retry-After", strconv.Itoa(int(fault.delay.Seconds())))
		return resp, err
	case faultSilentLate:
		if write.kind != "retrieve" && z.answers[key] == nil {
			answer := &simAnswer{}
			z.answers[key] = answer
			z.pending++
			time.AfterFunc(fault.delay, func() {
				z.mu.Lock()
				defer z.mu.Unlock()
				z.pending--
				z.logf("%s: a request from cycle %d takes effect only now", c.name, write.cycle)
				answer.status, answer.payload = z.carryOut(write)
				answer.done = true
			})
		}
		return silence()
	}
	// Every other fault hides whether there was an effect.
	if strings.HasSuffix(fault.kind, "after the effect") {
		if _, err := carryOut(); err != nil {
			return nil, err
		}
	}
	switch fault.kind {
	case faultErrorBefore, faultErrorAfter:
		return reply(failure(503, ""))
	case faultEmptyBefore, faultEmptyAfter:
		return reply(200, map[string]any{})
	case faultResetBefore, faultResetAfter:
		return nil, errors.New("connection reset by peer")
	}
	return silence()
}
