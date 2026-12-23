package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"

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

// write is one request that changes the zone.
type write struct {
	id    string              // the record it edits or deletes; empty for a create
	key   recordKey           // the record it should lead to; empty for a delete
	input porkbun.RecordInput // what that record should hold, in full
}

// landed reports whether the zone shows the result of the request. An edit may
// change nothing but the TTL, and until it has taken effect it can still undo a
// later change of the same record.
func (w write) landed(zone *index) bool {
	record, exists := zone.byID[w.id]
	if w.key == (recordKey{}) {
		return !exists
	}
	if exists {
		return zone.keyByID[w.id] == w.key && recordMatchesInput(record, w.input)
	}
	return slices.ContainsFunc(zone.byKey[w.key], func(id string) bool {
		return recordMatchesInput(zone.byID[id], w.input)
	})
}

// claim is an ownership record and what it is there for. Records are known by
// their IDs: one that a person adds later is not ours, even with the same content.
type claim struct {
	ownership *endpoint.Endpoint // with exactly one target
	written   []string           // IDs of the ownership records it stands for
	protected recordSet          // the type is empty if it is unclear which one is protected
	ours      []string           // IDs of the protected records that ExternalDNS made or took over
	void      bool               // none of ours is left, so the ownership record has to go
}

// unsettled is what a failed write leaves to be done for one name.
type unsettled struct {
	claims []claim
	write  write     // the request without a clear answer, if there was one
	until  time.Time // when to stop waiting for its result
}

func (u *unsettled) waiting() bool { return time.Now().Before(u.until) }

// unclear reports whether a request that failed may still take effect.
func unclear(err error) bool {
	var uncertain *porkbun.UncertainError
	return errors.As(err, &uncertain)
}

// settle puts a name's ownership records in order after a write failed because
// of cause.
//
// After a refusal, idx still tells what the zone holds of ExternalDNS's records.
// It began as a fresh read and has followed every write since. A new read could
// only add what someone else has done in the meantime, and a record that a person
// adds just then must not be mistaken for the one that was refused.
//
// After an unclear answer, the zone itself has to show what happened. Until it
// does, or settleTime has passed, ApplyChanges leaves the name alone, and
// Records looks again: a request that takes effect only after its name has been
// changed once more, or removed, would leave a record that nobody owns.
//
// The work outlives ctx for a bounded time. It matters most when ctx has just
// ended because the Pod is stopping: the list of open names is only in memory.
func (p *Provider) settle(ctx context.Context, batch *nameBatch, idx *index, cause error) error {
	if p.dryRun {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()

	open := &unsettled{claims: idx.claims(&batch.changes)}
	p.unsettled[batch.name] = open
	var err error
	if unclear(cause) {
		open.write, open.until = p.lastWrite, time.Now().Add(p.settleTime)
		var zone index
		zone, err = p.freshIndex(ctx)
		idx = &zone
	}
	if err == nil {
		err = p.resolve(ctx, idx, batch.name)
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("settle the ownership record: %w", err))
	}
	return cause
}

// resolve finishes names that a failed write has left open. What cannot be
// decided or done yet stays open.
//
// It must only run in Records, before the read that ExternalDNS plans from, and
// right after a failed write. ExternalDNS does not create an ownership record it
// has seen, so removing one between its read and its write would let it create
// the record without an owner.
func (p *Provider) resolve(ctx context.Context, zone *index, names ...string) error {
	var failed []error
	for _, name := range names {
		open := p.unsettled[name]
		if open.waiting() && !open.write.landed(zone) {
			continue
		}
		var left []claim
		for pos, c := range open.claims {
			c.void = c.void || !zone.holds(c, open.write)
			if !c.void {
				continue
			}
			err := p.withdraw(ctx, c, open.write, zone)
			if err == nil {
				continue
			}
			left = append(left, c)
			failed = append(failed, fmt.Errorf("delete %s/%s: %w", c.ownership.DNSName, c.ownership.RecordType, err))
			if !rejectsOneName(err) {
				// The next request would fail the same way.
				open.claims = append(left, open.claims[pos+1:]...)
				return errors.Join(failed...)
			}
		}
		if len(left) == 0 {
			delete(p.unsettled, name)
			continue
		}
		open.claims, open.until = left, time.Time{}
	}
	return errors.Join(failed...)
}

// withdraw deletes the ownership records of a void claim, but not one that
// someone has put in their place since.
func (p *Provider) withdraw(ctx context.Context, c claim, w write, zone *index) error {
	for _, id := range zone.ownershipIDs(c.ownership) {
		created := w.id == "" && zone.keyByID[id] == w.key
		if !created && !slices.Contains(c.written, id) {
			continue
		}
		err := p.deleteIndexedRecord(ctx, zone, id, "delete-ownership")
		if err == nil || unclear(err) {
			p.cache.invalidate()
		}
		if err != nil {
			return err
		}
	}
	return nil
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

// holdUnsettled holds every name that a failed write has left open. A second
// write on top of one whose outcome is unknown could end in either order.
func (p *Provider) holdUnsettled(batches []*nameBatch) {
	for _, batch := range batches {
		open, found := p.unsettled[batch.name]
		switch {
		case !found:
		case open.waiting():
			batch.hold(fmt.Errorf("the last change of this name got no clear answer from Porkbun; waiting until %s to see whether it took effect", open.until.Format(time.TimeOnly)))
		default:
			batch.hold(errors.New("the last change of this name failed, and its ownership record has yet to be checked or removed"))
		}
	}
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

// checkOwner refuses to act on an ownership record that shares its name with one
// of another owner. ExternalDNS sees only one of them, so to each of the two
// controllers the record may look like its own.
func (i *index) checkOwner(changes *plan.Changes) error {
	planned := map[string]map[string]bool{} // name of the ownership record -> owners
	_, ownership := splitOwnership(allEndpoints(changes))
	for _, ep := range ownership {
		if owner, plain := heritageOwner(ep.Targets[0]); plain {
			if planned[ep.DNSName] == nil {
				planned[ep.DNSName] = map[string]bool{}
			}
			planned[ep.DNSName][owner] = true
		}
	}
	for name, owners := range planned {
		for _, k := range i.byName[name] {
			if owner, plain := heritageOwner(k.target); plain && k.recType == endpoint.RecordTypeTXT && !owners[owner] {
				return validationErrorf("%s also names %q as the owner; delete the ownership record that is wrong", name, owner)
			}
		}
	}
	return nil
}

// checkMissingOwnership refuses a create that counts on another owner's ownership
// record. ExternalDNS adds none to a create if there is one already, whoever wrote
// it, for example a cluster that no longer exists. It would then take the record
// for the other owner's and never change it again, and that one might delete it.
//
// The plan does not say which record that is, so this looks at all whose name
// begins or ends with the first label of the created name. That of a wildcard
// name is replaced. If enough of them can be ours, the create passes.
func (i *index) checkMissingOwnership(changes *plan.Changes) error {
	primaries, ownership := splitOwnership(changes.Create)
	missing := len(primaries) - len(ownership)
	if missing <= 0 || primaries[0].Labels[endpoint.OwnerLabelKey] == "" {
		return nil
	}
	first, parent, _ := strings.Cut(primaries[0].DNSName, ".")
	var foreign []string
	for _, name := range sortedMapKeys(i.byName) {
		head, sameParent := strings.CutSuffix(name, "."+parent)
		if !sameParent || first != "*" && !strings.HasPrefix(head, first) && !strings.HasSuffix(head, first) {
			continue
		}
		owners := map[string]bool{}
		for _, k := range i.byName[name] {
			if k.recType != endpoint.RecordTypeTXT {
				continue
			}
			if owner, plain := heritageOwner(k.target); plain {
				owners[owner] = true
			} else if _, err := base64.StdEncoding.DecodeString(k.target); err == nil {
				// It may be encrypted, and then it may be ours.
				owners[primaries[0].Labels[endpoint.OwnerLabelKey]] = true
			}
		}
		if owners[primaries[0].Labels[endpoint.OwnerLabelKey]] && len(owners) == 1 {
			missing--
		} else if len(owners) > 0 {
			delete(owners, primaries[0].Labels[endpoint.OwnerLabelKey])
			foreign = append(foreign, fmt.Sprintf("%s (owner %q)", name, sortedMapKeys(owners)[0]))
		}
	}
	if missing <= 0 || len(foreign) == 0 {
		return nil
	}
	if len(foreign) > 5 {
		foreign = append(foreign[:5], "another one")
	}
	return validationErrorf("ExternalDNS would create it under the ownership record of another owner, and then never change it again: %s. Delete that TXT record if its owner no longer needs it", strings.Join(foreign, " or "))
}

// checkClaims refuses to change or delete a record whose ownership record is
// gone. ApplyChanges needs it when it does not know what ExternalDNS has read.
func (i *index) checkClaims(changes *plan.Changes) error {
	for _, eps := range [][]*endpoint.Endpoint{changes.Delete, changes.UpdateOld} {
		_, ownership := splitOwnership(eps)
		for _, ep := range ownership {
			if i.has(i.protectedSet(ep, eps)) && len(i.ownershipIDs(ep)) == 0 {
				return fmt.Errorf("its ownership record %s is gone", ep.DNSName)
			}
		}
	}
	return nil
}

// claims lists the ownership records that a plan writes or removes, each with
// the records it protects according to i.
func (i *index) claims(changes *plan.Changes) []claim {
	var claims []claim
	for _, eps := range [][]*endpoint.Endpoint{changes.Create, changes.UpdateNew, changes.Delete} {
		_, ownership := splitOwnership(eps)
		for _, ep := range ownership {
			c := claim{ownership: ep, written: i.ownershipIDs(ep), protected: i.protectedSet(ep, eps)}
			for id, k := range i.byName[c.protected.name] {
				if c.protected.contains(k) {
					c.ours = append(c.ours, id)
				}
			}
			claims = append(claims, c)
		}
	}
	return claims
}

// holds reports whether the zone has a record that a claim is there for: one of
// those known before, or the result of w. When in doubt it says yes, because a
// record without its ownership record is lost to ExternalDNS.
func (i *index) holds(c claim, w write) bool {
	if c.protected == (recordSet{c.ownership.DNSName, c.ownership.RecordType}) {
		// A TXT record that shares its name with its own ownership record cannot
		// be told apart from it.
		return true
	}
	for set := range i.unreadable {
		if c.protected.contains(recordKey{name: set.name, recType: set.recType}) {
			return true
		}
	}
	for _, id := range c.ours {
		if k, ok := i.keyByID[id]; ok && c.protected.contains(k) {
			return true
		}
	}
	return c.protected.contains(w.key) && len(i.byKey[w.key]) > 0
}

// contains reports whether a record belongs to the set. An empty type stands for
// any type.
func (s recordSet) contains(k recordKey) bool {
	return s.name == k.name && (s.recType == "" || s.recType == k.recType)
}

// has reports whether a record of the set exists, readable or not.
func (i *index) has(set recordSet) bool {
	for s := range i.unreadable {
		if set.contains(recordKey{name: s.name, recType: s.recType}) {
			return true
		}
	}
	for _, k := range i.byName[set.name] {
		if set.contains(k) {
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
	_, plain := heritageOwner(ownership.Targets[0])
	known := func(name string) bool {
		for _, k := range i.byName[name] {
			if _, owner := heritageOwner(k.target); k.recType == endpoint.RecordTypeTXT && (owner || !plain) {
				return true
			}
		}
		return slices.ContainsFunc(all, func(ep *endpoint.Endpoint) bool { return ep.DNSName == name })
	}
	name := ownership.DNSName
	for _, places := range [][][2]int{typeBesideLabel(name, set.name, types), typeInAffix(name, set.name, types)} {
		matches := map[string]struct{}{}
		for _, place := range places {
			found := strings.ToUpper(name[place[0]:place[1]])
			complete := true
			for other := range types {
				complete = complete && (other == found || known(name[:place[0]]+strings.ToLower(other)+name[place[1]:]))
			}
			if complete {
				matches[found] = struct{}{}
			}
		}
		if len(matches) > 0 {
			if len(matches) == 1 {
				set.recType = sortedMapKeys(matches)[0]
			}
			return set
		}
	}
	return set
}

// typeBesideLabel finds a record type where ExternalDNS writes it unless told
// otherwise: directly before the first label of the protected name, as in
// prefix-aaaa-www.example.com or aaaa-www-suffix.example.com. That label may look
// like a type itself, so this place counts before any other.
func typeBesideLabel(name, protected string, types map[string]struct{}) [][2]int {
	first, _, _ := strings.Cut(protected, ".")
	head := strings.TrimSuffix(name, strings.TrimPrefix(protected, first))
	var places [][2]int
	for recType := range types {
		joined := strings.ToLower(recType) + "-" + first
		if after, ok := strings.CutPrefix(head, joined); ok && (after == "" || !isAlphanumeric(after[0])) {
			places = append(places, [2]int{0, len(recType)})
		}
		if before, ok := strings.CutSuffix(head, joined); ok {
			places = append(places, [2]int{len(before), len(before) + len(recType)})
		}
	}
	return places
}

// typeInAffix finds a record type anywhere in what a prefix or suffix has added
// to the protected name.
func typeInAffix(name, protected string, types map[string]struct{}) [][2]int {
	first, _, _ := strings.Cut(protected, ".")
	head := strings.TrimSuffix(name, strings.TrimPrefix(protected, first))
	from, to := 0, len(head)
	if strings.HasSuffix(head, first) {
		to -= len(first)
	} else if strings.HasPrefix(head, first) {
		from = len(first)
	}
	var places [][2]int
	for recType := range types {
		for at := from; at+len(recType) <= to; at++ {
			if strings.EqualFold(name[at:at+len(recType)], recType) {
				places = append(places, [2]int{at, at + len(recType)})
			}
		}
	}
	return places
}

func isAlphanumeric(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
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
