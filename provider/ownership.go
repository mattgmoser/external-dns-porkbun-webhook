package provider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

// ExternalDNS keeps a TXT record beside every record it created, to know that it
// may change and delete it. A failed write can separate the two, and both halves
// do harm: a record without its ownership record is never updated or deleted
// again, and an ownership record without its record claims whatever a person
// later adds under that name, which policy=sync then deletes. The code in this
// file brings them back together.

const (
	// settleTimeout bounds the ownership work that follows a failed write. It is
	// enough for a read and several deletes at the client's one request per 1.1
	// seconds. Together with finishTime it stays within the 30 seconds that
	// Kubernetes gives a Pod to stop.
	settleTimeout = 10 * time.Second

	// defaultSettleTime is how long a request without a clear answer may still
	// take effect. Porkbun can go on working on it after the client has given up.
	defaultSettleTime = 2 * time.Minute
)

// leftover is an ownership record that a failed write may have separated from
// the record it protects.
type leftover struct {
	ownership *endpoint.Endpoint // with exactly one target
	protected recordSet          // the type is empty if it is unclear which one is protected
	existed   bool               // whether protected was there before the write
	settled   time.Time          // until then the write may still take effect; zero if its outcome is known
}

// unclear reports whether a request that failed may still take effect.
func unclear(err error) bool {
	var uncertain *porkbun.UncertainError
	return errors.As(err, &uncertain)
}

// decided reports whether the outcome of the write is known by now.
func (l leftover) decided(present bool) bool {
	return present != l.existed || !time.Now().Before(l.settled)
}

// settle deals with the ownership records of a name whose write failed because
// of cause. It removes those whose record is not there, going by a fresh read.
// What an unclear write may still change stays open, and Records comes back to
// it. Until that is done, ApplyChanges leaves the name alone.
//
// The work outlives ctx for a bounded time. It matters most when ctx has just
// ended because the Pod is stopping: the list of leftovers is only in memory.
func (p *Provider) settle(ctx context.Context, name string, cause error, work ...leftover) error {
	if p.dryRun || len(work) == 0 {
		return cause
	}
	if unclear(cause) {
		for i := range work {
			work[i].settled = time.Now().Add(p.settleTime)
		}
	}
	p.leftovers[name] = append(p.leftovers[name], work...)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	idx, err := p.freshIndex(ctx)
	if err == nil {
		err = p.resolveLeftovers(ctx, &idx, name)
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("settle the ownership record: %w", err))
	}
	return cause
}

// resolveLeftovers decides on the leftovers of some names, going by a fresh
// read. What cannot be decided or done yet stays on the list.
//
// It must only run in Records, before the read that ExternalDNS plans from, and
// right after a failed write. ExternalDNS does not create an ownership record it
// has seen, so removing one between its read and its write would let it create
// the record without an owner.
func (p *Provider) resolveLeftovers(ctx context.Context, idx *index, names ...string) error {
	var failed []error
	for _, name := range names {
		var open []leftover
		for pos, l := range p.leftovers[name] {
			present := idx.protects(l)
			if !l.decided(present) {
				open = append(open, l)
				continue
			}
			if present || len(idx.ownershipIDs(l.ownership)) == 0 {
				continue
			}
			p.cache.invalidate()
			err := p.deleteOwnership(ctx, l.ownership, idx)
			if err == nil {
				continue
			}
			failed = append(failed, fmt.Errorf("delete %s/%s: %w", l.ownership.DNSName, l.ownership.RecordType, err))
			if !rejectsOneName(err) {
				// The next request would fail the same way.
				p.leftovers[name] = append(open, p.leftovers[name][pos:]...)
				return errors.Join(failed...)
			}
			open = append(open, l)
		}
		if len(open) > 0 {
			p.leftovers[name] = open
		} else {
			delete(p.leftovers, name)
		}
	}
	return errors.Join(failed...)
}

// freshIndex reads the zone past the cache.
func (p *Provider) freshIndex(ctx context.Context) (index, error) {
	p.cache.invalidate()
	records, err := p.cachedRetrieve(ctx, p.cache.ttl)
	if err != nil {
		return index{}, fmt.Errorf("read the zone: %w", err)
	}
	return indexRecords(p.scopedRecords(records)), nil
}

// holdUnsettled holds every name that still has leftovers. A second write on
// top of one whose outcome is unknown could end in either order.
func (p *Provider) holdUnsettled(batches []*nameBatch) {
	for _, batch := range batches {
		for _, l := range p.leftovers[batch.name] {
			if time.Now().Before(l.settled) {
				batch.hold(fmt.Errorf("the last change of this name got no clear answer from Porkbun; waiting until %s to see whether it took effect", l.settled.Format(time.TimeOnly)))
			} else {
				batch.hold(fmt.Errorf("the last change of this name failed, and its ownership record %s has yet to be removed", l.ownership.DNSName))
			}
		}
	}
}

// createOwnership writes the ownership record of a record that is about to be
// created. It adds it to work, the list of what has to be settled if a later
// write fails, unless Porkbun refused it and there is nothing to settle.
func (p *Provider) createOwnership(ctx context.Context, ep *endpoint.Endpoint, batch *nameBatch, idx *index, work *[]leftover) error {
	set := idx.protectedSet(ep, batch.changes.Create)
	l := leftover{ownership: ep, protected: set, existed: idx.has(set)}
	err := p.writeOwnership(ctx, ep, nil, idx)
	if err == nil || unclear(err) {
		*work = append(*work, l)
	}
	return err
}

// writeOwnership leaves exactly one ownership record of this owner at ep's name,
// holding ep's value. One that is there already is edited in place, so that the
// name never lacks an owner in between. old is the value the registry means to
// replace, or nil.
func (p *Provider) writeOwnership(ctx context.Context, ep, old *endpoint.Endpoint, idx *index) error {
	target := ep.Targets[0]
	existing := idx.ownershipIDs(ep)
	if old != nil {
		existing = append(existing, idx.ownershipIDs(old)...)
	}
	if len(existing) > 0 && len(idx.match(ep.DNSName, ep.RecordType, target)) == 0 {
		if err := p.replaceRecord(ctx, ep, target, existing[0], idx, "edit-ownership"); err != nil {
			return err
		}
	} else if err := p.convergeTarget(ctx, ep, target, idx, "create-ownership", "edit-ownership"); err != nil {
		return err
	}
	for _, id := range existing {
		if idx.keyByID[id].target == target {
			continue
		}
		if err := p.deleteIndexedRecord(ctx, idx, id, "delete-old-ownership"); err != nil {
			return err
		}
	}
	return nil
}

// deleteOwnership removes every ownership record of this owner at ep's name.
func (p *Provider) deleteOwnership(ctx context.Context, ep *endpoint.Endpoint, idx *index) error {
	ids := idx.ownershipIDs(ep)
	if len(ids) == 0 {
		log.WithFields(log.Fields{"name": ep.DNSName, "protects": ep.Labels[endpoint.OwnedRecordLabelKey]}).
			Warn("no ownership record to delete; if an old ExternalDNS version left one without a record type in its name, delete that one by hand")
	}
	for _, id := range ids {
		if err := p.deleteIndexedRecord(ctx, idx, id, "delete-ownership"); err != nil {
			return err
		}
	}
	return nil
}

// ownershipIDs returns the ownership records at ep's name that belong to the
// owner named in ep. There should be one. ExternalDNS reads only the first value
// of a TXT record, so it would never notice a second one, which would outlive
// the record. Of an encrypted value only an exact match is known to be ours.
func (i *index) ownershipIDs(ep *endpoint.Endpoint) []string {
	owner, plain := heritageOwner(ep.Targets[0])
	var ids []string
	for id, k := range i.byName[ep.DNSName] {
		if k.recType != endpoint.RecordTypeTXT {
			continue
		}
		other, ok := heritageOwner(k.target)
		if k.target == ep.Targets[0] || plain && ok && other == owner {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// checkOwner refuses to put an ownership record next to one of another owner.
// Both controllers would then take the name for theirs.
func (i *index) checkOwner(creates []*endpoint.Endpoint) error {
	_, ownership := splitOwnership(creates)
	for _, ep := range ownership {
		mine, plain := heritageOwner(ep.Targets[0])
		for _, k := range i.byName[ep.DNSName] {
			if k.recType != endpoint.RecordTypeTXT {
				continue
			}
			if owner, ok := heritageOwner(k.target); plain && ok && owner != mine {
				return validationErrorf("%s says that the name belongs to the owner %q", ep.DNSName, owner)
			}
		}
	}
	return nil
}

// protects reports whether the record behind a leftover is there. When in doubt
// it says yes, because removing the ownership record is what does the damage.
func (i *index) protects(l leftover) bool {
	if l.protected.name == "" || l.protected == (recordSet{l.ownership.DNSName, l.ownership.RecordType}) {
		// A TXT record that shares its name with its own ownership record cannot
		// be told apart from it.
		return true
	}
	return i.has(l.protected)
}

// has reports whether a record of the set exists, readable or not. An empty
// type stands for any type.
func (i *index) has(set recordSet) bool {
	for s := range i.unreadable {
		if s.name == set.name && (set.recType == "" || s.recType == set.recType) {
			return true
		}
	}
	for _, k := range i.byName[set.name] {
		if set.recType == "" || k.recType == set.recType {
			return true
		}
	}
	return false
}

// protectedSet returns the records that an ownership record in eps protects. The
// registry only says which name that is. The type follows from the order: there
// is one ownership record for each of the name's record types, in the same order.
//
// A create leaves out those that already exist. The type then has to come from
// the ownership record's own name, whose layout is up to the user's prefix or
// suffix. It is the type that can be swapped for each of the others to give the
// name of another ownership record. If that is not unique, the type stays empty.
func (i *index) protectedSet(ownership *endpoint.Endpoint, eps []*endpoint.Endpoint) recordSet {
	set := recordSet{name: canonicalDNSName(ownership.Labels[endpoint.OwnedRecordLabelKey])}
	primaries, all := splitOwnership(eps)
	if len(primaries) == len(all) {
		for pos, ep := range all {
			if ep == ownership {
				set.recType = primaries[pos].RecordType
			}
		}
		return set
	}

	types := map[string]struct{}{}
	for _, ep := range primaries {
		types[ep.RecordType] = struct{}{}
	}
	siblings := map[string]bool{}
	for _, ep := range all {
		siblings[ep.DNSName] = true
	}
	var matches []string
	for candidate := range types {
		if i.namedAfter(ownership.DNSName, candidate, types, siblings) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 1 {
		set.recType = matches[0]
	}
	return set
}

// namedAfter reports whether an ownership record's name contains recType in a
// place where every other type gives the name of another ownership record, one
// of siblings or one in the zone.
func (i *index) namedAfter(name, recType string, types map[string]struct{}, siblings map[string]bool) bool {
	part := strings.ToLower(recType)
	for at := 0; at+len(part) <= len(name); at++ {
		if name[at:at+len(part)] != part {
			continue
		}
		complete := true
		for other := range types {
			sibling := name[:at] + strings.ToLower(other) + name[at+len(part):]
			if other != recType && !siblings[sibling] && !i.has(recordSet{sibling, endpoint.RecordTypeTXT}) {
				complete = false
				break
			}
		}
		if complete {
			return true
		}
	}
	return false
}

// heritageOwner returns the owner named by an ownership TXT value. It reports
// false for any other text, including an encrypted ownership value.
func heritageOwner(value string) (string, bool) {
	labels, err := endpoint.NewLabelsFromStringPlain(value)
	if err != nil {
		return "", false
	}
	owner, ok := labels[endpoint.OwnerLabelKey]
	return owner, ok
}

// splitOwnership separates a name's own records from the ownership TXT records
// the registry generated for them.
func splitOwnership(eps []*endpoint.Endpoint) (primaries, ownership []*endpoint.Endpoint) {
	for _, ep := range eps {
		if isRegistryOwnershipTXT(ep) {
			ownership = append(ownership, ep)
		} else {
			primaries = append(primaries, ep)
		}
	}
	return primaries, ownership
}
