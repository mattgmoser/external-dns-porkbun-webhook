package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

// history is everything that happens to one zone.
type history struct {
	seed     int64
	domain   string
	clusters []simConfig
	names    []string // that a cluster may want
	seeded   []porkbun.Record
	steps    []simStep
	limit    int                 // most records the zone may hold, until the calm
	poison   map[string]simFault // what every write about a name meets, until the calm
}

// simStep is one cycle of one cluster, and what goes wrong in it.
type simStep struct {
	cluster     int
	wishes      map[string][]simWish // what changes in the cluster; nil if a name is gone
	readFaults  map[int]simFault     // by request
	writeFaults map[int]simFault
	before      []simAct // what people do before ExternalDNS reads the zone,
	between     []simAct // between its read and its write,
	after       []simAct // and after the cycle
	probes      bool     // the readiness check runs at those times
	pause       time.Duration
	deadline    time.Duration
	stopAt      int // the Pod is asked to stop before this request
	killAt      int // the process dies instead of sending this request
	restart     bool
	gap         time.Duration // until the next step
}

// simAct is something a person does at Porkbun.
type simAct struct {
	kind          string
	name, recType string
	content       string
	cluster       int // whose ownership record it is about
}

const (
	actAdd     = "adds a record"
	actEdit    = "edits a record"
	actDelete  = "deletes a record"
	actDisown  = "deletes the ownership record"
	actHand    = "hands the ownership record to someone else"
	actClaim   = "adds a second ownership record of the same owner"
	actComment = "adds other text beside the ownership record"

	calmCycles = 8
	// A name that never gets a clear answer ends every batch, and those after it
	// have to wait until ExternalDNS, whose order is random, sends them first.
	mostUnluckyCycles = 60
)

func (h history) String() string {
	var b strings.Builder
	for _, c := range h.clusters {
		fmt.Fprintf(&b, "  %s: prefix %q, suffix %q, %T, types %v, cache %s, encrypted %t, max deletes %d, filter %v\n",
			c.name, c.prefix, c.suffix, c.policy, c.recordTypes, c.cacheTTL, c.encrypt, c.maxDeletes, c.filter)
	}
	for _, r := range h.seeded {
		fmt.Fprintf(&b, "  in %s from the start: %s %s %s\n", h.domain, r.Name, r.Type, r.Content)
	}
	if h.limit > 0 || len(h.poison) > 0 {
		fmt.Fprintf(&b, "  the zone holds %d records at most (0: any number), writes always fail at %v\n", h.limit, h.poison)
	}
	for i, s := range h.steps {
		fmt.Fprintf(&b, "  step %d: %s wants %v%s\n", i+1, h.clusters[s.cluster].name, s.wishes, simList(", ",
			"read faults ", s.readFaults, "write faults ", s.writeFaults, "before ", s.before, "between ", s.between, "after ", s.after,
			"probes ", s.probes, "pause ", s.pause, "deadline ", s.deadline, "stop at ", s.stopAt, "kill at ", s.killAt, "restart ", s.restart, "gap ", s.gap))
	}
	return b.String()
}

// simulation is a history while it is played.
type simulation struct {
	history
	zone *simZone
	// left holds the ownership records that may outlive their record. This is a
	// limit the README describes: ExternalDNS then takes whatever is added at that
	// name for its own.
	left map[string]bool
}

// leave notes that an ownership record may outlive its record. Records that people
// have already added under its name are affected as well.
func (s *simulation) leave(ownershipName string) {
	s.left[ownershipName] = true
	for _, c := range s.zone.clusters {
		set := c.ownership[ownershipName]
		if own, _ := c.ownershipOf(set.name, set.recType); len(own) > 0 {
			for _, r := range s.zone.set(set.name, set.recType) {
				r.adoptable[c.name] = true
			}
		}
	}
}

// run plays the history and returns what went wrong, and a log.
func (h history) run() (problems, log []string) {
	z := newSimZone(h.domain)
	z.mu.Lock()
	defer z.mu.Unlock()
	z.limit, z.poison = h.limit, h.poison
	s := &simulation{history: h, zone: z, left: map[string]bool{}}
	for i, cfg := range h.clusters {
		z.newCluster(cfg, h.names, h.seed*31+int64(i))
	}
	for _, rec := range h.seeded {
		r := z.add(rec, byHand)
		for _, c := range z.clusters {
			// An ownership record without its record, from an earlier crash.
			if _, ok := c.ownership[r.Name]; ok && c.ownerOf(r.Content) == c.name {
				r.by, s.left[r.Name] = c.name, true
			}
		}
	}
	for _, step := range h.steps {
		s.cycle(z.clusters[step.cluster], step)
		z.outside(func() { time.Sleep(step.gap) })
	}
	if len(h.poison) > 0 {
		z.logf("--- only one name still fails")
		s.waitForTheOthers()
	}
	z.limit, z.poison = 0, nil
	z.logf("--- calm")
	for i := range calmCycles {
		s.quiet(i == calmCycles-1)
	}
	s.judge()
	z.log = append(z.log, "zone at the end:")
	for _, r := range z.sorted() {
		z.log = append(z.log, "  "+r.String())
	}
	return z.problems, z.log
}

// quiet is a minute in which nobody does anything. In the last one, there must be
// nothing left to do.
func (s *simulation) quiet(last bool) {
	for _, c := range s.zone.clusters {
		changes := c.changes
		s.cycle(c, simStep{})
		if last && c.changes != changes && !c.encrypt {
			s.zone.problem("%s still writes in the last calm cycle", c.name)
		}
	}
	s.zone.outside(func() { time.Sleep(time.Minute) })
}

// waitForTheOthers checks that a name that always fails cannot keep the others from
// being updated.
func (s *simulation) waitForTheOthers() {
	z := s.zone
	for range mostUnluckyCycles {
		problems, log := len(z.problems), len(z.log)
		for _, c := range z.clusters {
			for _, name := range c.names {
				if _, sick := s.poison[name]; !sick {
					s.judgeName(c, name)
				}
			}
		}
		if len(z.problems) == problems {
			return
		}
		z.problems, z.log = z.problems[:problems], z.log[:log]
		s.quiet(false)
	}
	z.problem("one name that always fails has kept others from being updated for %d cycles", mostUnluckyCycles)
}

// cycle is one reconciliation of ExternalDNS.
func (s *simulation) cycle(c *simCluster, step simStep) {
	z := s.zone
	c.cycles++
	c.lastErr = nil
	c.keeps, c.invalid, c.removed = map[string]bool{}, map[string]bool{}, map[string]bool{}
	for name, wishes := range step.wishes {
		c.wishes[name] = wishes
	}
	probe := func() {
		if step.probes {
			c.begin(nil, 0, 0, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			z.outside(func() { _ = c.provider.Ready(ctx) })
		}
	}

	s.people(step.before)
	probe()
	z.logf("%s: cycle %d", c.name, c.cycles)
	c.begin(step.readFaults, 0, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var current []*endpoint.Endpoint
	var err error
	s.call(c, func() { current, err = c.registry.Records(ctx) })
	if err == nil {
		var changes *plan.Changes
		if changes, err = c.plan(current); err == nil {
			s.people(step.between)
			probe()
			z.outside(func() { time.Sleep(step.pause) })
			if changes.HasChanges() {
				z.logf("%s: plan: %s", c.name, describePlan(changes))
				err = s.apply(c, changes, step)
			}
		}
	}
	if err != nil {
		z.logf("%s: %v", c.name, err)
		c.lastErr = err
	}

	c.begin(nil, 0, 0, nil)
	if c.stopped || step.restart {
		// A new process does not know what the old one had yet to clean up.
		for _, name := range c.openOwnership() {
			s.leave(name)
		}
		if c.killed { // and the old one had no time to clean up at all
			for name, set := range c.ownership {
				if own, _ := c.ownershipOf(set.name, set.recType); len(own) > 0 && len(z.set(set.name, set.recType)) == 0 {
					s.leave(name)
				}
			}
		}
		z.logf("%s: a new Pod starts", c.name)
		c.stopped, c.killed = false, false
		c.restart()
	}
	s.people(step.after)
	probe()
}

func (s *simulation) apply(c *simCluster, changes *plan.Changes, step simStep) (err error) {
	deadline := step.deadline
	if deadline == 0 {
		deadline = 270 * time.Second // the default of APPLY_TIMEOUT
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	c.begin(step.writeFaults, step.stopAt, step.killAt, cancel)
	s.call(c, func() { err = c.registry.ApplyChanges(ctx, changes) })
	return err
}

// call makes a call of ExternalDNS. As in the server, the readiness check and the
// metrics do not wait for it.
func (s *simulation) call(c *simCluster, call func()) {
	s.zone.outside(func() {
		ctx, cancel := context.WithCancel(context.Background())
		var checks sync.WaitGroup
		checks.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case <-time.After(15 * time.Second):
					_ = c.provider.Ready(ctx)
					c.provider.OnHold()
				}
			}
		})
		call()
		cancel()
		checks.Wait()
	})
}

// people lets people act at Porkbun.
func (s *simulation) people(acts []simAct) {
	for _, act := range acts {
		if s.person(act) {
			s.zone.logf("a person %s: %s %s %s", act.kind, act.name, act.recType, act.content)
			ownershipName := s.zone.clusters[act.cluster].ownershipName(act.name, act.recType)
			s.zone.touched[act.name], s.zone.touched[ownershipName] = time.Now(), time.Now()
		}
	}
}

func madeByHand(r *simRecord) bool { return r.by == byHand }

// person reports whether there was anything to do.
func (s *simulation) person(act simAct) bool {
	z := s.zone
	c := z.clusters[act.cluster]
	ownershipName := c.ownershipName(act.name, act.recType)
	own, _ := c.ownershipOf(act.name, act.recType)
	set := z.set(act.name, act.recType)
	add := func(name, recType, content string) *simRecord {
		rec := porkbun.Record{Name: name, Type: recType, Content: content, TTL: "600"}
		if recType == "MX" {
			rec.Prio = "10"
		}
		if z.refusal(rec) != "" {
			return nil
		}
		return z.add(rec, byHand)
	}

	switch act.kind {
	case actAdd:
		joins := map[string]bool{}
		for _, other := range z.clusters {
			if own, _ := other.ownershipOf(act.name, act.recType); len(own) > 0 {
				joins[other.name] = len(set) > 0 || slices.ContainsFunc(own, madeByHand) ||
					s.left[other.ownershipName(act.name, act.recType)] || other.awaits(porkbun.Record{Name: act.name, Type: act.recType, Content: act.content})
			}
		}
		r := add(act.name, act.recType, act.content)
		if r != nil {
			r.adoptable = joins
		}
		return r != nil
	case actEdit, actDelete:
		if len(set) == 0 {
			return false
		}
		r := set[0]
		if act.kind == actDelete {
			delete(z.records, r.ID)
			if len(set) == 1 { // ExternalDNS does not notice what is left behind
				for _, other := range z.clusters {
					s.leave(other.ownershipName(act.name, act.recType))
				}
			}
		} else {
			changed := r.Record
			changed.Content = act.content
			if changed == r.Record || z.refusal(changed) != "" {
				return false
			}
			for _, other := range z.clusters {
				if other.awaits(r.Record) {
					r.by = byHand
				}
			}
			r.Record = changed
		}
		return true
	case actDisown, actHand:
		for i, r := range own {
			if act.kind == actHand && i == 0 {
				r.Content, r.by = simHeritage("someone-else", ""), byHand
			} else {
				delete(z.records, r.ID)
			}
		}
		for _, r := range set { // without it, the records are no longer the cluster's
			delete(r.adoptable, c.name)
			if len(own) > 0 && r.by == c.name {
				r.by = byHand
			}
		}
		return len(own) > 0
	case actClaim:
		if len(own) == 0 || c.encrypt {
			return false
		}
		r := add(ownershipName, "TXT", simHeritage(c.name, "ingress/default/"+act.content))
		if r == nil {
			return false
		}
		// Accepted: this says that the cluster owns whatever is there or will be.
		for _, r := range append(set, r) {
			r.adoptable[c.name] = true
		}
		return true
	case actComment:
		return add(ownershipName, "TXT", act.content) != nil
	}
	panic("unknown act " + act.kind)
}

// awaits reports whether the cluster has had no answer yet to its request for just
// this record, and does not know that the record is its own.
//
// Accepted: until then it goes by what the record holds. If a person adds the very
// same one, the cluster takes it for its own, and if a person changes the one that
// it made, the cluster takes it for someone else's. For a record that has changed
// its type this could be better: the provider knows the ID, but only as that of a
// record of the old type.
func (c *simCluster) awaits(r porkbun.Record) bool {
	key := recordKey{r.Name, viewType(r.Type), r.Content}
	open := c.provider.unsettled[r.Name]
	return open != nil && open.write.key == key && !slices.ContainsFunc(open.claims, func(known claim) bool {
		return known.protected.contains(key) && slices.Contains(known.ours, r.ID)
	})
}

func simHeritage(owner, resource string) string {
	labels := endpoint.Labels{endpoint.OwnerLabelKey: owner}
	if resource != "" {
		labels[endpoint.ResourceLabelKey] = resource
	}
	return labels.SerializePlain(false)
}

// judge looks at the zone after the calm.
func (s *simulation) judge() {
	z := s.zone
	if z.pending > 0 {
		z.problem("a request is still on its way, so this history is too short")
	}
	for _, c := range z.clusters {
		if n := len(c.provider.unsettled); n > 0 {
			z.problem("%s still has %d names to settle", c.name, n)
		}
		for _, name := range sortedMapKeys(c.ownership) {
			set := c.ownership[name]
			if !z.unclear[set.name] {
				s.judgeOwnership(c, name, set)
			}
		}
		for _, name := range c.names {
			s.judgeName(c, name)
		}
	}
}

func (s *simulation) judgeOwnership(c *simCluster, name string, set recordSet) {
	z := s.zone
	own, foreign := c.ownershipOf(set.name, set.recType)
	records := z.set(set.name, set.recType)
	// Accepted: nobody but the person who added a second ownership record knows
	// about it, if its record goes before ExternalDNS has seen the two together.
	if len(records) == 0 {
		own = slices.DeleteFunc(own, madeByHand)
	}
	if len(own) > 1 && !c.encrypt && !slices.ContainsFunc(own, madeByHand) {
		z.problem("%s has %d ownership records called %s", c.name, len(own), name)
	}
	if len(own) > 0 && len(records) == 0 && !s.left[name] && !readsTwoWays(set.name) {
		z.problem("%s left the ownership record %s behind, without a %s record at %s", c.name, name, set.recType, set.name)
	}
	for _, r := range records {
		if r.by != c.name {
			continue
		}
		// ExternalDNS adds no ownership record of its own beside one of another owner.
		if len(own) == 0 && len(foreign) == 0 {
			z.problem("%s has lost track of a record, which has no ownership record: %s", c.name, r)
		}
		if _, sync := c.policy.(*plan.SyncPolicy); sync && c.maxDeletes == 0 && len(own) > 0 && len(c.wishes[set.name]) == 0 {
			z.problem("%s still has a record that nobody wants any more: %s", c.name, r)
		}
	}
}

// readsTwoWays reports whether a name begins with a record type. An ownership
// record such as a.a.example.com can then belong to more than one record, and the
// provider keeps it when in doubt.
func readsTwoWays(name string) bool {
	first, _, _ := strings.Cut(name, ".")
	return managedType(first)
}

// judgeName compares a name with what the cluster wants there, unless something of
// someone else is in the way.
func (s *simulation) judgeName(c *simCluster, name string) {
	z := s.zone
	wanted := map[string]simWish{}
	for _, w := range c.wishes[name] {
		if !w.publishable() {
			return // held on purpose
		}
		wanted[w.recType] = w
	}
	if len(wanted) > 1 {
		delete(wanted, "CNAME") // ExternalDNS drops it beside anything else
	}
	var held *HeldError
	if c.maxDeletes > 0 && errors.As(c.lastErr, &held) {
		return // some names stay as they are until a person raises the limit
	}
	if len(wanted) == 0 || z.unclear[name] {
		return
	}
	for _, r := range z.sorted() {
		if r.Name != name {
			continue
		}
		_, isWanted := wanted[viewType(r.Type)]
		own, foreign := c.ownershipOf(name, r.Type)
		ours := r.by == c.name || r.adoptable[c.name] && len(own) > 0
		if !ours || len(foreign) > 0 {
			return
		}
		if _, sync := c.policy.(*plan.SyncPolicy); !sync && !isWanted {
			return // it stays, and ExternalDNS adds nothing that conflicts with it
		}
	}
	for recType := range wanted {
		if _, foreign := c.ownershipOf(name, recType); len(foreign) > 0 {
			return
		}
	}

	for recType, w := range wanted {
		var got []string
		for _, r := range z.set(name, recType) {
			content := r.Content
			switch recType {
			case "MX":
				content = r.Prio + " " + content
			case "SRV":
				content = r.Prio + " " + content + "."
			}
			got = append(got, content)
			if want := fmt.Sprint(max(600, w.ttl)); r.TTL != want {
				z.problem("%s wants ttl %s: %s", c.name, want, r)
			}
			if isAlias := r.Type == "ALIAS"; recType == "CNAME" && isAlias != (w.alias || name == z.domain) {
				z.problem("%s wants %s at %s: %s", c.name, w, name, r)
			}
		}
		slices.Sort(got)
		if want := slices.Sorted(slices.Values(w.targets)); !slices.Equal(got, want) {
			z.problem("%s wants %s %v at %s, not %v (last error: %v)", c.name, recType, want, name, got, c.lastErr)
		}
		if own, _ := c.ownershipOf(name, recType); len(own) == 0 {
			z.problem("%s has no ownership record for %s %s", c.name, name, recType)
		}
	}
}
