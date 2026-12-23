// Package provider implements the external-dns Provider interface against the
// Porkbun DNS API.
//
// Mapping:
//
//	Porkbun Record.Name (FQDN) ↔ external-dns endpoint.DNSName (FQDN)
//	Porkbun Record.Content     ↔ endpoint.Targets[0]   (one record per target)
//	Porkbun Record.Type        ↔ endpoint.RecordType
//	Porkbun Record.TTL         ↔ endpoint.RecordTTL
//	Porkbun Record.Prio        ↔ the priority field in MX/SRV targets
//
// Porkbun stores records per domain. Multiple records with the same name+type
// but different content represent multi-target endpoints (e.g. round-robin A).
// We collapse these into one external-dns endpoint with multiple Targets, and
// expand back when applying changes.
package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

const (
	// finishTime is how much longer than its request a DNS name may take once
	// work on it has started. A name needs a few requests, and a Pod that stops
	// between two of them would leave it half changed.
	finishTime = 10 * time.Second

	// readinessMaxAge is how old a cached read may be for Ready to count it,
	// however long the cache lasts otherwise.
	readinessMaxAge = time.Minute
)

// Provider implements the external-dns webhook provider for Porkbun.
type Provider struct {
	client       *porkbun.Client
	domain       string                 // Porkbun zone, e.g. "example.com"
	domainFilter *endpoint.DomainFilter // optional further-restricted scope
	include      []string               // validated explicit include filters
	dryRun       bool
	maxDeletes   int
	settleTime   time.Duration
	logged       onceSet

	// operation is held during a call, so that Records cannot see a change of
	// several requests half done. It guards the fields below.
	operation opLock
	cache     *recordCache
	view      zoneView              // the zone as Records last returned it; nil once a batch has used it
	unread    bool                  // the last batch came without a read before it
	unsettled map[string]*unsettled // names a failed write has left open, by the name of their batch
	lastWrite write                 // the latest request that changes the zone

	// holdMu guards what AdjustEndpoints and OnHold need, which run without
	// waiting for another call to finish.
	holdMu        sync.Mutex
	rejected      map[string]error // why the latest AdjustEndpoints could not represent a name, by every spelling
	rejectedNames map[string]bool  // the same names, each once
	openNames     []string         // the names in unsettled
}

// Config configures a Provider.
type Config struct {
	APIKey       string
	SecretAPIKey string
	Domain       string                 // the Porkbun zone (root domain)
	DomainFilter *endpoint.DomainFilter // optional; defaults to {Domain}
	DryRun       bool
	CacheTTL     time.Duration // 0 = no caching
	MaxDeletes   int           // most names one batch may remove; 0 = no limit

	// OnRequest, if set, is told the operation and outcome of every request to
	// Porkbun. The outcomes are the porkbun.Outcome constants.
	OnRequest func(operation, outcome string)
}

// ValidationError reports a caller-supplied change set that the provider
// cannot safely or losslessly apply. Callers may use errors.As to distinguish
// these errors from Porkbun connectivity and API failures.
type ValidationError struct {
	Err error
}

func (e *ValidationError) Error() string {
	if e == nil || e.Err == nil {
		return "invalid provider change set"
	}
	return "invalid provider change set: " + e.Err.Error()
}

// Unwrap exposes the underlying validation failure.
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func validationErrorf(format string, args ...any) error {
	return &ValidationError{Err: fmt.Errorf(format, args...)}
}

// New constructs a Provider.
func New(cfg Config) (*Provider, error) {
	if cfg.APIKey == "" || cfg.SecretAPIKey == "" {
		return nil, fmt.Errorf("api credentials required")
	}
	zone := canonicalDNSName(cfg.Domain)
	if zone == "" {
		return nil, fmt.Errorf("domain required")
	}
	if err := validateDNSName(zone, false); err != nil {
		return nil, fmt.Errorf("invalid domain %q: %w", cfg.Domain, err)
	}
	cfg.Domain = zone
	domainFilter, include, err := validatedDomainFilter(cfg.DomainFilter, zone)
	if err != nil {
		return nil, err
	}
	cfg.DomainFilter = domainFilter
	p := &Provider{
		domain:       cfg.Domain,
		domainFilter: cfg.DomainFilter,
		include:      include,
		dryRun:       cfg.DryRun,
		maxDeletes:   cfg.MaxDeletes,
		settleTime:   defaultSettleTime,
		operation:    make(opLock, 1),
		cache:        newRecordCache(cfg.CacheTTL),
		unsettled:    make(map[string]*unsettled),
	}
	p.client = porkbun.New(cfg.APIKey, cfg.SecretAPIKey,
		porkbun.WithWarningHandler(p.logPorkbunWarnings),
		porkbun.WithRequestObserver(func(operation, outcome string, err error) {
			if cfg.OnRequest != nil {
				cfg.OnRequest(operation, outcome)
			}
			// A retry can hide these, and throttling would then only show up as
			// slowness. Refusals are reported with the name they concern.
			if outcome == porkbun.OutcomeRateLimited || outcome == porkbun.OutcomeFailed {
				log.WithFields(log.Fields{"operation": operation, "outcome": outcome}).
					WithError(err).Warn("a request to Porkbun did not succeed")
			}
		}))
	return p, nil
}

// logPorkbunWarnings passes on what Porkbun says about a request it accepted,
// once per message, because the same one comes with every write. The usual one
// explains why records that were stored do not resolve: the domain is delegated
// to other nameservers.
func (p *Provider) logPorkbunWarnings(warnings []string) {
	for _, warning := range warnings {
		if p.logged.first("warning " + warning) {
			log.WithFields(log.Fields{"zone": p.domain, "warning": warning}).
				Warn("Porkbun accepted the request but attached a warning")
		}
	}
}

// Ping verifies credentials work. Call once at startup.
func (p *Provider) Ping(ctx context.Context) error { return p.client.Ping(ctx) }

// GetDomainFilter returns the domain filter so external-dns can pre-filter.
func (p *Provider) GetDomainFilter() *endpoint.DomainFilter { return p.domainFilter }

// Manages reports whether a DNS name, in any spelling a source may use, is in
// the scope of this provider. It accepts every name that the filter returned by
// GetDomainFilter matches, so ExternalDNS ignores whatever it does not accept.
func (p *Provider) Manages(name string) bool {
	return slices.ContainsFunc(spellings(name), p.nameInScope)
}

// ErrBusy means Ready could not check the zone because a batch is being
// written. It says nothing about whether Porkbun is reachable.
var ErrBusy = errors.New("a batch is being written")

// Ready checks that Porkbun accepts the credentials and that the zone can be
// read. It returns ErrBusy instead of waiting for a write in progress: a large
// batch goes on for minutes, and waiting would use up the caller's deadline and
// report a working provider as unreachable.
//
// It only reads. It runs at any time, also between the read that ExternalDNS
// plans from and the write that follows, when nothing else may change the zone.
func (p *Provider) Ready(ctx context.Context) error {
	if !p.operation.tryLock() {
		return ErrBusy
	}
	defer p.operation.unlock()
	_, err := p.cachedRetrieve(ctx, readinessMaxAge)
	return err
}

// Records returns the current state of the world (the records we manage).
func (p *Provider) Records(ctx context.Context) ([]*endpoint.Endpoint, error) {
	if err := p.operation.lock(ctx); err != nil {
		return nil, fmt.Errorf("wait for the running operation: %w", err)
	}
	defer p.operation.unlock()

	defer p.publishOpenNames()
	if len(p.unsettled) > 0 {
		zone, err := p.freshIndex(ctx)
		if err != nil {
			return nil, err
		}
		// ExternalDNS does not wait forever for this answer. The random order of
		// the names gives each of them its turn, even if Porkbun keeps refusing
		// others.
		cleanupCtx, cancel := context.WithTimeout(ctx, settleTimeout)
		err = p.resolve(cleanupCtx, &zone, slices.Collect(maps.Keys(p.unsettled))...)
		cancel()
		if err != nil {
			// The names concerned stay held, so no other name has to wait.
			log.WithError(err).Warn("an earlier change could not be settled yet")
		}
	}
	records, err := p.cachedRetrieve(ctx, p.cache.ttl)
	if err != nil {
		return nil, err
	}
	p.view = viewOf(records)
	return p.endpoints(records), nil
}

// endpoints turns the records of the zone into the form ExternalDNS plans with.
func (p *Provider) endpoints(records []porkbun.Record) []*endpoint.Endpoint {
	// Collapse same name+type into one endpoint with multiple targets. Target
	// multiplicity is deliberately retained: if Porkbun contains duplicate
	// records, ExternalDNS can plan an update and updateEndpoint can remove the
	// extras rather than permanently hiding the drift.
	grouped := map[recordSet]*endpoint.Endpoint{}
	for _, r := range records {
		actualType := strings.ToUpper(strings.TrimSpace(r.Type))
		if !managedType(actualType) {
			continue
		}
		name := canonicalDNSName(r.Name)
		if !p.nameInScope(name) {
			continue
		}
		k, target, err := readRecord(r)
		if err != nil {
			// One record this provider cannot read must not hide the rest of the
			// zone. ApplyChanges finds it again and refuses to touch its name and
			// type, so leaving it out here cannot make a plan overwrite it.
			p.warnUnreadable(r, err)
			continue
		}
		rawTTL, validTTL := parseRecordTTL(r)
		if !validTTL {
			rawTTL = 0
		}
		ttl := endpoint.TTL(effectiveTTL(endpoint.TTL(rawTTL)))
		ep, ok := grouped[k]
		if !ok {
			ep = &endpoint.Endpoint{
				DNSName:    k.name,
				RecordType: k.recType,
				RecordTTL:  ttl,
			}
			grouped[k] = ep
		} else if ttl != ep.RecordTTL {
			// A DNS RRset should have one TTL. Mark drift so ExternalDNS's v0.22
			// planner schedules an update even when the minimum happens to equal
			// the desired TTL.
			ep.SetProviderSpecificProperty(providerSpecificTTLDrift, providerSpecificTTLDriftEnabled)
			if ttl < ep.RecordTTL {
				ep.RecordTTL = ttl
			}
		}
		if !validTTL || rawTTL != int64(ttl) {
			// Porkbun applies a 600-second floor. Surface a legacy/unset raw TTL
			// so it is repaired rather than hidden behind the effective value.
			ep.SetProviderSpecificProperty(providerSpecificTTLDrift, providerSpecificTTLDriftEnabled)
		}
		if actualType == "ALIAS" {
			ep.SetProviderSpecificProperty(providerSpecificAlias, "true")
		}
		ep.Targets = append(ep.Targets, target)
	}

	out := make([]*endpoint.Endpoint, 0, len(grouped))
	for _, ep := range grouped {
		sortTargets(ep)
		sortProviderSpecific(ep)
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DNSName != out[j].DNSName {
			return out[i].DNSName < out[j].DNSName
		}
		return out[i].RecordType < out[j].RecordType
	})
	return out
}

// ApplyChanges applies a batch to Porkbun one DNS name at a time.
//
// Names are independent. One whose changes are invalid, that has changed since
// ExternalDNS read it, or that Porkbun rejects, is left alone and reported in a
// HeldError once the rest of the batch has been applied, so a single bad
// hostname cannot stop DNS sync for the others. A failure that is not about one
// record, such as an expired deadline, an unreachable API or refused
// credentials, stops the batch. A name that has been started is finished even
// then, so whatever was applied stays applied, and ExternalDNS plans only the
// remainder next time.
func (p *Provider) ApplyChanges(ctx context.Context, changes *plan.Changes) error {
	if err := p.operation.lock(ctx); err != nil {
		return fmt.Errorf("wait for the running operation: %w", err)
	}
	defer p.operation.unlock()
	defer p.publishOpenNames()
	seen := p.view
	p.view = nil
	skipped := seen == nil && !p.unread
	p.unread = seen == nil

	batches, err := p.splitByName(changes)
	if err != nil {
		return err
	}
	p.holdRejected(batches)
	held := &HeldError{}
	result := func(err error) error {
		for _, batch := range batches {
			if batch.err != nil {
				held.Names = append(held.Names, HeldName{Name: batch.name, Err: batch.err})
			}
		}
		switch {
		case len(held.Names) == 0:
			return err
		case err == nil:
			return held
		}
		return errors.Join(err, held)
	}
	if len(ready(batches)) == 0 {
		return result(nil)
	}

	// Whatever happens next, the cached view is no longer worth trusting: a
	// failed read may mean that access was revoked.
	p.cache.invalidate()
	defer p.cache.invalidate()
	current, err := p.client.Retrieve(ctx, p.domain)
	if err != nil {
		return result(fmt.Errorf("retrieve before apply: %w", err))
	}
	idx := indexRecords(p.scopedRecords(current))
	p.forgetFinished(&idx)
	p.holdUnsettled(batches)
	drift := compareViews(seen, viewOf(current))
	drift.skipped = skipped
	for _, batch := range ready(batches) {
		if err := p.checkZone(&batch.changes, drift, &idx); err != nil {
			batch.hold(err)
		}
	}
	limitDeletes(batches, p.maxDeletes, &idx)

	for _, batch := range takeTurns(ready(batches)) {
		if err := ctx.Err(); err != nil {
			return result(err)
		}
		nameCtx, done := outlive(ctx, finishTime)
		err := p.applyName(nameCtx, batch, &idx)
		if err != nil {
			err = p.settle(nameCtx, batch, &idx, err)
		}
		done()
		if err == nil {
			continue
		}
		if !rejectsOneName(err) {
			return result(err)
		}
		batch.hold(err)
	}
	return result(nil)
}

// outlive returns a context that ends some time after its parent does.
func outlive(parent context.Context, extra time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() { time.AfterFunc(extra, cancel) })
	return ctx, func() { stop(); cancel() }
}

// checkZone compares the plan for one name with the zone as it is now, before
// anything is written.
func (p *Provider) checkZone(changes *plan.Changes, drift *drift, idx *index) error {
	if err := drift.check(changes, idx); err != nil {
		return err
	}
	if err := idx.checkReadable(changes); err != nil {
		return err
	}
	if err := idx.checkOwner(changes); err != nil {
		return err
	}
	return p.checkExclusion(changes, idx)
}

// applyName applies the changes for one DNS name. The layouts were validated by
// splitByName, before the first request of the batch.
func (p *Provider) applyName(ctx context.Context, batch *nameBatch, idx *index) error {
	changes := &batch.changes
	oldPrimaries, _ := splitOwnership(changes.Delete)
	newPrimaries, _ := splitOwnership(changes.Create)
	if len(oldPrimaries) > 0 && len(newPrimaries) > 0 {
		if err := p.applyUpdates(ctx, batch, idx); err != nil {
			return err
		}
		return p.changeType(ctx, batch, idx)
	}
	if err := p.applyDeletes(ctx, batch, idx); err != nil {
		return err
	}
	if err := p.applyUpdates(ctx, batch, idx); err != nil {
		return err
	}
	return p.applyCreates(ctx, batch, idx)
}

// changeType replaces a name's records with records of another type, such as
// when an Ingress address changes from an IP address to a hostname. ExternalDNS
// sends that as a delete plus a create. In that order the name would have no
// record in between, and none at all if Porkbun refused the new one.
//
// Instead, the new ownership records are written first, then a record that is
// going away is rewritten in place, and the old ownership records go last. A
// CNAME or ALIAS cannot take the place of several addresses at once: all but one
// of them have to go before. An A record is kept if there is one, because that is
// what most clients can use if Porkbun refuses the new record.
func (p *Provider) changeType(ctx context.Context, batch *nameBatch, idx *index) error {
	oldPrimaries, oldOwnership := splitOwnership(batch.changes.Delete)
	newPrimaries, newOwnership := splitOwnership(batch.changes.Create)

	// What most clients need comes first and goes last, so that a refusal or an
	// outage halfway does not leave them without an answer.
	slices.SortStableFunc(newPrimaries, func(a, b *endpoint.Endpoint) int { return typeRank(a) - typeRank(b) })
	slices.SortStableFunc(oldPrimaries, func(a, b *endpoint.Endpoint) int { return typeRank(b) - typeRank(a) })
	var obsolete []string
	for _, ep := range oldPrimaries {
		for _, target := range sortedMapKeys(uniqueStrings(ep.Targets)) {
			obsolete = append(obsolete, idx.match(ep.DNSName, ep.RecordType, target)...)
		}
	}

	for _, ep := range newOwnership {
		if err := p.writeOwnership(ctx, ep, nil, idx); err != nil {
			return fmt.Errorf("create %s/%s: %w", ep.DNSName, ep.RecordType, err)
		}
	}
	for _, ep := range newPrimaries {
		for _, target := range ep.Targets {
			in, err := p.recordInput(ep, target)
			if err != nil {
				return fmt.Errorf("replace the records of %s/%s: %w", ep.DNSName, ep.RecordType, err)
			}
			// Records that exclude the new one make room for it, and the last of them
			// becomes the new one.
			rivals := idx.excluding(obsolete, in.Type)
			for ; len(rivals) > 1; rivals = rivals[1:] {
				if err := p.deleteIndexedRecord(ctx, idx, rivals[0], "delete-on-type-change"); err != nil {
					return fmt.Errorf("make room for %s/%s: %w", ep.DNSName, ep.RecordType, err)
				}
				obsolete = without(obsolete, rivals[0])
			}
			if len(obsolete) > 0 && len(idx.match(ep.DNSName, ep.RecordType, target)) == 0 {
				old := append(rivals, obsolete...)[0]
				err = p.replaceRecord(ctx, ep, target, old, idx, "replace-on-type-change")
				obsolete = without(obsolete, old)
			} else {
				err = p.convergeTarget(ctx, ep, target, idx, "create-on-type-change", "edit-on-type-change")
			}
			if err != nil {
				return fmt.Errorf("replace the records of %s/%s: %w", ep.DNSName, ep.RecordType, err)
			}
		}
	}
	for _, id := range obsolete {
		if err := p.deleteIndexedRecord(ctx, idx, id, "delete-on-type-change"); err != nil {
			return fmt.Errorf("finish the change to %s/%s: %w", newPrimaries[0].DNSName, newPrimaries[0].RecordType, err)
		}
	}
	for _, ep := range oldOwnership {
		if err := p.deleteOwnership(ctx, ep, idx); err != nil {
			return fmt.Errorf("delete %s/%s: %w", ep.DNSName, ep.RecordType, err)
		}
	}
	return nil
}

// excludes reports whether Porkbun refuses records of two types at one name. A
// CNAME stands alone. An ALIAS is one that Porkbun's name servers resolve
// themselves: it may share its name with text or mail records, for example, but
// not with addresses. Porkbun's documentation only mentions the CNAME.
func excludes(a, b string) bool {
	if a == endpoint.RecordTypeCNAME || b == endpoint.RecordTypeCNAME {
		return true
	}
	flat := func(t string) bool { return t == "ALIAS" }
	address := func(t string) bool { return t == endpoint.RecordTypeA || t == endpoint.RecordTypeAAAA }
	return flat(a) && (flat(b) || address(b)) || flat(b) && address(a)
}

// excluding returns those records that exclude one of the given Porkbun type.
func (i *index) excluding(ids []string, recType string) []string {
	var out []string
	for _, id := range ids {
		if excludes(recType, strings.ToUpper(strings.TrimSpace(i.byID[id].Type))) {
			out = append(out, id)
		}
	}
	return out
}

func without(ids []string, id string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(other string) bool { return other == id })
}

// typeRank orders record types by how many clients depend on them.
func typeRank(ep *endpoint.Endpoint) int {
	switch ep.RecordType {
	case endpoint.RecordTypeA:
		return 0
	case endpoint.RecordTypeAAAA:
		return 1
	case endpoint.RecordTypeCNAME:
		return 2
	}
	return 3
}

// applyDeletes removes one name's records. The TXT registry sends deletes as
// [primaries..., ownership TXTs...]. Each pair is processed together, the record
// before its ownership record, so that what remains after a failure is still
// recognized as ExternalDNS's own.
func (p *Provider) applyDeletes(ctx context.Context, batch *nameBatch, idx *index) error {
	pairs, paired, err := registryDeletePairs(batch.changes.Delete)
	if err != nil {
		return validationErrorf("delete layout: %v", err)
	}
	if !paired {
		// Provider-only callers do not necessarily use the TXT registry.
		for _, ep := range batch.changes.Delete {
			if err := p.deleteEndpoint(ctx, ep, idx); err != nil {
				return fmt.Errorf("delete %s/%s: %w", ep.DNSName, ep.RecordType, err)
			}
		}
		return nil
	}
	for _, pair := range pairs {
		if err := p.deleteEndpoint(ctx, pair.primary, idx); err != nil {
			return fmt.Errorf("delete %s/%s: %w", pair.primary.DNSName, pair.primary.RecordType, err)
		}
		if err := p.deleteOwnership(ctx, pair.ownership, idx); err != nil {
			return fmt.Errorf("delete %s/%s: %w", pair.ownership.DNSName, pair.ownership.RecordType, err)
		}
	}
	return nil
}

// applyUpdates converges one name's existing records. The TXT registry appends
// ownership updates in the same paired layout as deletes. Each ownership record
// is converged before its primary, so a failed primary mutation never becomes
// unowned.
func (p *Provider) applyUpdates(ctx context.Context, batch *nameBatch, idx *index) error {
	updateOld, updateNew := batch.changes.UpdateOld, batch.changes.UpdateNew
	pairs, paired, err := registryUpdatePairs(updateOld, updateNew)
	if err != nil {
		return validationErrorf("update layout: %v", err)
	}
	if !paired {
		for i, newEP := range updateNew {
			if err := p.updateEndpoint(ctx, updateOld[i], newEP, idx); err != nil {
				return fmt.Errorf("update %s/%s: %w", newEP.DNSName, newEP.RecordType, err)
			}
		}
		return nil
	}
	for _, pair := range pairs {
		if err := p.writeOwnership(ctx, pair.ownershipNew, pair.ownershipOld, idx); err != nil {
			return fmt.Errorf("update %s/%s: %w", pair.ownershipNew.DNSName, pair.ownershipNew.RecordType, err)
		}
		if err := p.updateEndpoint(ctx, pair.primaryOld, pair.primaryNew, idx); err != nil {
			return fmt.Errorf("update %s/%s: %w", pair.primaryNew.DNSName, pair.primaryNew.RecordType, err)
		}
	}
	return nil
}

// applyCreates creates one name's records. ExternalDNS's TXT registry appends
// ownership records after the records they protect. They are written first
// instead, so a record can never exist without its owner. If a later create
// fails, settle removes those that protect nothing.
func (p *Provider) applyCreates(ctx context.Context, batch *nameBatch, idx *index) error {
	primaries, ownership := splitOwnership(batch.changes.Create)
	for _, ep := range ownership {
		if err := p.writeOwnership(ctx, ep, nil, idx); err != nil {
			return fmt.Errorf("create %s/%s: %w", ep.DNSName, ep.RecordType, err)
		}
	}
	for _, ep := range primaries {
		for _, target := range ep.Targets {
			if err := p.convergeTarget(ctx, ep, target, idx, "create", "edit-on-create"); err != nil {
				return fmt.Errorf("create %s/%s: %w", ep.DNSName, ep.RecordType, err)
			}
		}
	}
	return nil
}

type registryDeletePair struct {
	primary   *endpoint.Endpoint
	ownership *endpoint.Endpoint
}

type registryUpdatePair struct {
	primaryOld   *endpoint.Endpoint
	primaryNew   *endpoint.Endpoint
	ownershipOld *endpoint.Endpoint
	ownershipNew *endpoint.Endpoint
}

// validateRegistryCreateLayout verifies the partial one-to-one layout used by
// v0.22 creates: generated ownership records are a suffix, but the suffix can
// be shorter than the primary prefix when an ownership TXT already exists.
func validateRegistryCreateLayout(creates []*endpoint.Endpoint) error {
	ownershipStart := -1
	for i, ep := range creates {
		if isRegistryOwnershipTXT(ep) {
			ownershipStart = i
			break
		}
	}
	if ownershipStart == -1 {
		return nil
	}
	if ownershipStart == 0 {
		return fmt.Errorf("generated ownership records must follow primary creates")
	}
	if len(creates)-ownershipStart > ownershipStart {
		return fmt.Errorf("generated ownership records cannot outnumber primary creates")
	}

	primaryNames := make(map[string]struct{}, ownershipStart)
	for _, primary := range creates[:ownershipStart] {
		if isRegistryOwnershipTXT(primary) {
			return fmt.Errorf("generated ownership records must follow all primary creates")
		}
		primaryNames[primary.DNSName] = struct{}{}
	}
	for i, ownership := range creates[ownershipStart:] {
		if !isRegistryOwnershipTXT(ownership) {
			return fmt.Errorf("primary create[%d] follows generated ownership records", ownershipStart+i)
		}
		if len(ownership.Targets) != 1 {
			return fmt.Errorf("ownership create[%d] must contain exactly one target", ownershipStart+i)
		}
		ownedName := canonicalDNSName(ownership.Labels[endpoint.OwnedRecordLabelKey])
		if _, ok := primaryNames[ownedName]; !ok {
			return fmt.Errorf("ownership create[%d] protects %q without a matching primary", ownershipStart+i, ownedName)
		}
	}
	if len(creates)-ownershipStart == ownershipStart {
		for i, ownership := range creates[ownershipStart:] {
			ownedName := canonicalDNSName(ownership.Labels[endpoint.OwnedRecordLabelKey])
			if ownedName != creates[i].DNSName {
				return fmt.Errorf("ownership create[%d] protects %q, want %q", ownershipStart+i, ownedName, creates[i].DNSName)
			}
		}
	}
	return nil
}

// registryDeletePairs recognizes the exact layout emitted by ExternalDNS's
// v0.22 TXT registry. A batch with no generated ownership records is left in
// provider-native order. Once a generated ownership record is present, the
// entire layout must be unambiguous before any Porkbun request is made.
func registryDeletePairs(deletes []*endpoint.Endpoint) ([]registryDeletePair, bool, error) {
	ownershipStart := -1
	for i, ep := range deletes {
		if isRegistryOwnershipTXT(ep) {
			ownershipStart = i
			break
		}
	}
	if ownershipStart == -1 {
		return nil, false, nil
	}
	if ownershipStart == 0 || len(deletes) != 2*ownershipStart {
		return nil, false, fmt.Errorf("generated ownership records must be a one-to-one suffix for primary deletes")
	}

	pairs := make([]registryDeletePair, ownershipStart)
	for i := 0; i < ownershipStart; i++ {
		primary, ownership := deletes[i], deletes[ownershipStart+i]
		if isRegistryOwnershipTXT(primary) || !isRegistryOwnershipTXT(ownership) {
			return nil, false, fmt.Errorf("generated ownership records must follow all primary deletes")
		}
		if len(ownership.Targets) != 1 {
			return nil, false, fmt.Errorf("ownership delete[%d] must contain exactly one target", ownershipStart+i)
		}
		ownedName := canonicalDNSName(ownership.Labels[endpoint.OwnedRecordLabelKey])
		if ownedName == "" || ownedName != primary.DNSName {
			return nil, false, fmt.Errorf("ownership delete[%d] protects %q, want %q", ownershipStart+i, ownedName, primary.DNSName)
		}
		pairs[i] = registryDeletePair{primary: primary, ownership: ownership}
	}
	return pairs, true, nil
}

// registryUpdatePairs recognizes the one-to-one ownership suffix appended to
// both update slices by ExternalDNS's v0.22 TXT registry.
func registryUpdatePairs(oldEndpoints, newEndpoints []*endpoint.Endpoint) ([]registryUpdatePair, bool, error) {
	oldStart, newStart := -1, -1
	for i, ep := range oldEndpoints {
		if isRegistryOwnershipTXT(ep) {
			oldStart = i
			break
		}
	}
	for i, ep := range newEndpoints {
		if isRegistryOwnershipTXT(ep) {
			newStart = i
			break
		}
	}
	if oldStart == -1 && newStart == -1 {
		return nil, false, nil
	}
	if oldStart <= 0 || newStart != oldStart || len(oldEndpoints) != 2*oldStart || len(newEndpoints) != 2*newStart {
		return nil, false, fmt.Errorf("generated ownership records must be matching one-to-one suffixes for primary updates")
	}

	pairs := make([]registryUpdatePair, oldStart)
	for i := 0; i < oldStart; i++ {
		primaryOld, primaryNew := oldEndpoints[i], newEndpoints[i]
		ownershipOld, ownershipNew := oldEndpoints[oldStart+i], newEndpoints[newStart+i]
		if isRegistryOwnershipTXT(primaryOld) || isRegistryOwnershipTXT(primaryNew) ||
			!isRegistryOwnershipTXT(ownershipOld) || !isRegistryOwnershipTXT(ownershipNew) {
			return nil, false, fmt.Errorf("generated ownership records must follow all primary updates")
		}
		if len(ownershipOld.Targets) != 1 || len(ownershipNew.Targets) != 1 {
			return nil, false, fmt.Errorf("ownership update[%d] must contain exactly one old and new target", oldStart+i)
		}
		oldOwnedName := canonicalDNSName(ownershipOld.Labels[endpoint.OwnedRecordLabelKey])
		newOwnedName := canonicalDNSName(ownershipNew.Labels[endpoint.OwnedRecordLabelKey])
		if oldOwnedName != primaryOld.DNSName || newOwnedName != primaryNew.DNSName {
			return nil, false, fmt.Errorf("ownership update[%d] does not protect its paired primary", oldStart+i)
		}
		pairs[i] = registryUpdatePair{
			primaryOld: primaryOld, primaryNew: primaryNew,
			ownershipOld: ownershipOld, ownershipNew: ownershipNew,
		}
	}
	return pairs, true, nil
}

// AdjustEndpoints canonicalizes desired endpoints before ExternalDNS compares
// them with the current records, and raises TTLs to Porkbun's 600-second floor.
//
// An endpoint this provider cannot represent is not an error for the request:
// that would make ExternalDNS exit and stop DNS sync for every name. It goes back
// with its details unchanged, and its name is remembered. ExternalDNS may still
// drop it, because its filters do not match the spelling or the type, and then
// plan nothing but the deletion of the record that is live today. So
// ApplyChanges refuses every change to a remembered name, whatever it is.
func (p *Provider) AdjustEndpoints(eps []*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	rejected := map[string]error{} // by every spelling
	names := map[string]bool{}     // the same, once per name
	addressed := map[string]bool{} // names with an address that can be published
	unsupported := map[string]error{}
	for _, ep := range eps {
		if ep == nil || !p.Manages(ep.DNSName) {
			continue
		}
		key := plannerKey(ep.DNSName)
		if !managedType(ep.RecordType) {
			// Not an error by itself. ExternalDNS ignores the types it was not told
			// to manage, and the name may have other records that it does manage.
			unsupported[ep.DNSName] = fmt.Errorf("unsupported record type %q", ep.RecordType)
			continue
		}
		// adjustEndpoint replaces the slices it changes, so a shallow copy is
		// enough to leave ep untouched when it fails.
		adjusted := *ep
		err := p.adjustEndpoint(&adjusted, canonicalDNSName(ep.DNSName))
		if err == nil {
			*ep = adjusted
			if isAddress(ep.RecordType) {
				addressed[key] = true
			}
			continue
		}
		log.WithFields(log.Fields{
			"name": ep.DNSName, "type": ep.RecordType, "resource": ep.Labels[endpoint.ResourceLabelKey],
		}).WithError(err).Warn("endpoint cannot be published at Porkbun; its DNS name will be left as it is")
		names[key] = true
		for _, spelling := range spellings(ep.DNSName) {
			rejected[spelling] = err
		}
		// Use the spelling ExternalDNS compares with, so that it normally sees a
		// change of the current record instead of an unrelated name.
		ep.DNSName = plannerName(ep.DNSName)
		ep.RecordType = strings.ToUpper(strings.TrimSpace(ep.RecordType))
	}
	// If a source asks for an unsupported type and no address, the plan for that
	// name may be to delete its address, and nothing would take its place.
	for name, err := range unsupported {
		if addressed[plannerKey(name)] {
			continue
		}
		if p.logged.first("type " + name + " " + err.Error()) {
			log.WithField("name", name).WithError(err).Warn("this name asks for a record type that Porkbun does not have, and for no address; it will be left as it is")
		}
		names[plannerKey(name)] = true
		for _, spelling := range spellings(name) {
			rejected[spelling] = err
		}
	}
	p.holdMu.Lock()
	p.rejected, p.rejectedNames = rejected, names
	p.holdMu.Unlock()
	return eps, nil
}

// OnHold counts the DNS names that the provider refuses to change at the moment:
// those with an endpoint it cannot publish, those a failed write has left open,
// and others, which a batch has just held. ExternalDNS drops some endpoints and
// then has nothing to change, so not every name on hold shows up in a batch.
func (p *Provider) OnHold(others ...HeldName) int {
	p.holdMu.Lock()
	defer p.holdMu.Unlock()
	names := maps.Clone(p.rejectedNames)
	if names == nil {
		names = map[string]bool{}
	}
	for _, name := range p.openNames {
		names[name] = true
	}
	for _, other := range others {
		names[other.Name] = true
	}
	return len(names)
}

// publishOpenNames makes the names that are not settled available to OnHold,
// which must not wait for a running batch.
func (p *Provider) publishOpenNames() {
	p.holdMu.Lock()
	defer p.holdMu.Unlock()
	p.openNames = slices.Collect(maps.Keys(p.unsettled))
}

// holdRejected holds every name for which the latest AdjustEndpoints got an
// endpoint it could not represent. ExternalDNS calls it in every cycle, before
// ApplyChanges.
func (p *Provider) holdRejected(batches []*nameBatch) {
	p.holdMu.Lock()
	defer p.holdMu.Unlock()
	for _, batch := range batches {
		if err, ok := p.rejected[batch.name]; ok {
			batch.hold(fmt.Errorf("an endpoint for this name cannot be published: %w", err))
		}
	}
}

// ----- internals -----

func (p *Provider) cachedRetrieve(ctx context.Context, maxAge time.Duration) ([]porkbun.Record, error) {
	if recs, ok := p.cache.get(maxAge); ok {
		return recs, nil
	}
	recs, err := p.client.Retrieve(ctx, p.domain)
	if err != nil {
		return nil, err
	}
	p.cache.set(recs)
	return recs, nil
}

// warnUnreadable logs a record that cannot be decoded, once for as long as it
// stays the same. Records runs several times a minute.
func (p *Provider) warnUnreadable(r porkbun.Record, err error) {
	key := strings.Join([]string{r.ID, r.Name, r.Type, r.Prio, r.Content}, "\x1f")
	if !p.logged.first("record " + key) {
		return
	}
	log.WithFields(log.Fields{"id": r.ID, "name": r.Name, "type": r.Type}).WithError(err).
		Warn("ignoring a Porkbun record this provider cannot read; its name and type will not be changed")
}

// sortTargets orders targets for a stable view. ExternalDNS's TXT registry only
// looks at the first value of a TXT record, so an ownership value goes ahead of
// any other text that shares its name. Otherwise a site-verification string
// that sorts earlier would hide who owns the record.
func sortTargets(ep *endpoint.Endpoint) {
	sort.Slice(ep.Targets, func(i, j int) bool {
		if ep.RecordType == endpoint.RecordTypeTXT {
			_, iOwner := heritageOwner(ep.Targets[i])
			_, jOwner := heritageOwner(ep.Targets[j])
			if iOwner != jOwner {
				return iOwner
			}
		}
		return ep.Targets[i] < ep.Targets[j]
	})
}

func (p *Provider) inFilter(name string) bool {
	return matchesExplicitFilters(p.include, canonicalDNSName(name))
}

// convergeTarget ensures one exact Porkbun record exists for an endpoint
// target. It makes Create replay-safe against TTL or CNAME/ALIAS drift and is
// shared with Update so duplicate cleanup has one implementation.
func (p *Provider) convergeTarget(
	ctx context.Context,
	ep *endpoint.Endpoint,
	target string,
	idx *index,
	createAction string,
	editAction string,
) error {
	in, err := p.recordInput(ep, target)
	if err != nil {
		return err
	}
	ids := idx.match(ep.DNSName, ep.RecordType, target)
	if len(ids) == 0 {
		log.WithFields(log.Fields{
			"action": createAction, "name": ep.DNSName, "type": in.Type,
			"target": target, "ttl": in.TTL, "dry_run": p.dryRun,
		}).Info("apply")
		if p.dryRun {
			return idx.replace(dryRunRecordID(ep, target), ep.DNSName, in)
		}
		p.lastWrite = write{key: recordKey{ep.DNSName, ep.RecordType, target}, input: in}
		id, err := p.client.Create(ctx, p.domain, in)
		if err != nil {
			return err
		}
		log.WithFields(log.Fields{"name": ep.DNSName, "type": in.Type, "id": id}).Debug("created")
		return idx.replace(id, ep.DNSName, in)
	}

	keeper := preferredRecordID(ids, idx, in)
	// Remove copies before editing the keeper. The name keeps an answer either
	// way, and the edit then never turns one record into a copy of another,
	// which Porkbun refuses for creates and does not specify for edits.
	for _, id := range ids {
		if id == keeper {
			continue
		}
		if err := p.deleteIndexedRecord(ctx, idx, id, "delete-duplicate"); err != nil {
			return err
		}
	}
	if recordMatchesInput(idx.byID[keeper], in) {
		log.WithFields(log.Fields{
			"action": "skip-existing", "name": ep.DNSName, "type": in.Type,
			"target": target, "id": keeper, "dry_run": p.dryRun,
		}).Info("apply")
		return nil
	}
	return p.replaceRecord(ctx, ep, target, keeper, idx, editAction)
}

func dryRunRecordID(ep *endpoint.Endpoint, target string) string {
	return "dry-run:create:" + ep.DNSName + "|" + ep.RecordType + "|" + target
}

func (p *Provider) nameInScope(name string) bool {
	return withinZone(name, p.domain) && p.inFilter(name)
}

func (p *Provider) scopedRecords(records []porkbun.Record) []porkbun.Record {
	scoped := make([]porkbun.Record, 0, len(records))
	for _, record := range records {
		if p.nameInScope(canonicalDNSName(record.Name)) {
			scoped = append(scoped, record)
		}
	}
	return scoped
}

// deleteEndpoint deletes all Porkbun records matching name+type+target.
func (p *Provider) deleteEndpoint(ctx context.Context, ep *endpoint.Endpoint, idx *index) error {
	seen := make(map[string]struct{}, len(ep.Targets))
	for _, target := range ep.Targets {
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		ids := idx.match(ep.DNSName, ep.RecordType, target)
		if len(ids) == 0 {
			log.WithFields(log.Fields{"name": ep.DNSName, "type": ep.RecordType, "target": target}).
				Warn("delete requested but no matching record found; skipping")
			continue
		}
		for _, id := range ids {
			log.WithFields(log.Fields{
				"action":  "delete",
				"name":    ep.DNSName,
				"type":    ep.RecordType,
				"target":  target,
				"id":      id,
				"dry_run": p.dryRun,
			}).Info("apply")
			if !p.dryRun {
				p.lastWrite = write{id: id}
				if err := p.client.Delete(ctx, p.domain, id); err != nil {
					return err
				}
			}
			idx.remove(id)
		}
	}
	return nil
}

func (p *Provider) deleteIndexedRecord(ctx context.Context, idx *index, id, action string) error {
	r, ok := idx.byID[id]
	if !ok {
		return nil
	}
	_, target, err := recordToEndpointTarget(r)
	if err != nil {
		return err
	}
	log.WithFields(log.Fields{
		"action": action, "name": canonicalDNSName(r.Name), "type": r.Type,
		"target": target, "id": id, "dry_run": p.dryRun,
	}).Info("apply")
	if !p.dryRun {
		p.lastWrite = write{id: id}
		if err := p.client.Delete(ctx, p.domain, id); err != nil {
			return err
		}
	}
	idx.remove(id)
	return nil
}

// updateEndpoint converges each external target to exactly one Porkbun record.
// This both handles target additions/removals and repairs duplicate records. A
// matching record with the desired TTL is preferred as the keeper.
//
// A record whose target is going away is rewritten in place into a target that
// is new, so the name keeps resolving throughout and a rejected change leaves
// the old answer standing. Deleting first would leave a single-target name with
// no record until the create succeeded, and resolvers cache that absence.
// Records are only deleted once every new target is in place.
func (p *Provider) updateEndpoint(ctx context.Context, oldEP, newEP *endpoint.Endpoint, idx *index) error {
	var oldTargetList []string
	if oldEP != nil {
		oldTargetList = oldEP.Targets
	}
	oldTargets := uniqueStrings(oldTargetList)
	newTargets := uniqueStrings(newEP.Targets)

	var obsolete []string
	for _, target := range sortedMapKeys(oldTargets) {
		if _, keep := newTargets[target]; !keep {
			obsolete = append(obsolete, idx.match(newEP.DNSName, newEP.RecordType, target)...)
		}
	}

	for _, target := range sortedMapKeys(newTargets) {
		if len(obsolete) > 0 && len(idx.match(newEP.DNSName, newEP.RecordType, target)) == 0 {
			if err := p.replaceRecord(ctx, newEP, target, obsolete[0], idx, "replace-on-update"); err != nil {
				return err
			}
			obsolete = obsolete[1:]
			continue
		}
		if err := p.convergeTarget(ctx, newEP, target, idx, "create-on-update", "edit-on-update"); err != nil {
			return err
		}
	}

	for _, id := range obsolete {
		if err := p.deleteIndexedRecord(ctx, idx, id, "delete-on-update"); err != nil {
			return err
		}
	}
	return nil
}

// replaceRecord rewrites the record with the given ID, whatever its type, to
// hold target.
func (p *Provider) replaceRecord(ctx context.Context, ep *endpoint.Endpoint, target, id string, idx *index, action string) error {
	in, err := p.recordInput(ep, target)
	if err != nil {
		return err
	}
	log.WithFields(log.Fields{
		"action": action, "name": ep.DNSName, "type": in.Type,
		"target": target, "id": id, "ttl": in.TTL, "dry_run": p.dryRun,
	}).Info("apply")
	if !p.dryRun {
		p.lastWrite = write{id: id, key: recordKey{ep.DNSName, ep.RecordType, target}, input: in}
		if err := p.client.Edit(ctx, p.domain, id, in); err != nil {
			return err
		}
	}
	return idx.replace(id, ep.DNSName, in)
}

// subdomainOf turns "argocd.k3s.example.com" into "argocd.k3s" for zone "example.com".
// Returns "" for the root.
func (p *Provider) subdomainOf(fqdn string) string {
	fqdn = canonicalDNSName(fqdn)
	if fqdn == p.domain {
		return ""
	}
	if strings.HasSuffix(fqdn, "."+p.domain) {
		return strings.TrimSuffix(fqdn, "."+p.domain)
	}
	// ApplyChanges validates scope before any API call; keep this defensive
	// fallback for package-internal callers.
	return fqdn
}

// managedType returns true for record types we'll round-trip.
// ALIAS is exposed to ExternalDNS as CNAME and mapped back on writes.
func managedType(t string) bool {
	switch strings.ToUpper(strings.TrimSpace(t)) {
	case "A", "AAAA", "MX", "CNAME", "ALIAS", "TXT", "NS", "SRV", "TLSA", "CAA", "SSHFP", "HTTPS", "SVCB":
		return true
	}
	return false
}

// isAddress reports whether records of a type make a name resolve.
func isAddress(recType string) bool {
	return recType == endpoint.RecordTypeA || recType == endpoint.RecordTypeAAAA || recType == endpoint.RecordTypeCNAME
}

func managedEndpointType(t string) bool {
	return managedType(t) && strings.ToUpper(strings.TrimSpace(t)) != "ALIAS"
}

// normaliseContent strips quoting Porkbun adds for TXT records so external-dns
// sees the raw text.
func normaliseContent(recType, content string) string {
	if strings.ToUpper(recType) == "TXT" {
		// Porkbun stores TXT as-is (no quoting), but some upstream tools
		// double-quote. Unwrap a single layer of "..." if present.
		if len(content) >= 2 && content[0] == '"' && content[len(content)-1] == '"' {
			content = content[1 : len(content)-1]
		}
	}
	return content
}

// serialiseContent prepares an endpoint target for sending to Porkbun.
func serialiseContent(recType, target string) string {
	if strings.ToUpper(recType) == "TXT" {
		// external-dns sometimes wraps TXT in quotes; Porkbun wants raw.
		if len(target) >= 2 && target[0] == '"' && target[len(target)-1] == '"' {
			return target[1 : len(target)-1]
		}
		return target
	}
	return target
}

// ttlString converts an endpoint TTL (int seconds, may be 0/unset) to Porkbun's string field.
func ttlString(ttl endpoint.TTL) string {
	return strconv.FormatInt(effectiveTTL(ttl), 10)
}

// ----- record indexing -----

// recordSet identifies the records that share one name and type, as
// ExternalDNS sees them: an ALIAS is part of the CNAME set.
type recordSet struct {
	name, recType string
}

type recordKey struct {
	name, recType, target string
}

type index struct {
	byKey      map[recordKey][]string
	byName     map[string]map[string]recordKey // name -> record ID -> key
	byID       map[string]porkbun.Record
	keyByID    map[string]recordKey
	unreadable map[recordSet]error
	foreign    map[string]string // name -> a type there that this provider does not manage
}

// readRecord decodes one Porkbun record of a managed type. When it fails, the
// record set still says where the unreadable record is.
func readRecord(r porkbun.Record) (recordSet, string, error) {
	set := recordSet{name: canonicalDNSName(r.Name), recType: strings.ToUpper(strings.TrimSpace(r.Type))}
	if set.recType == "ALIAS" {
		set.recType = endpoint.RecordTypeCNAME
	}
	if err := validateDNSName(set.name, true); err != nil {
		return set, "", fmt.Errorf("invalid Porkbun record name %q: %w", r.Name, err)
	}
	_, target, err := recordToEndpointTarget(r)
	if err != nil {
		return set, "", fmt.Errorf("decode Porkbun record %s/%s id=%s: %w", set.name, r.Type, r.ID, err)
	}
	return set, target, nil
}

func indexRecords(records []porkbun.Record) index {
	idx := index{
		byKey:      map[recordKey][]string{},
		byName:     map[string]map[string]recordKey{},
		byID:       map[string]porkbun.Record{},
		keyByID:    map[string]recordKey{},
		unreadable: map[recordSet]error{},
		foreign:    map[string]string{},
	}
	for _, r := range records {
		if !managedType(r.Type) {
			idx.foreign[canonicalDNSName(r.Name)] = strings.ToUpper(strings.TrimSpace(r.Type))
			continue
		}
		set, target, err := readRecord(r)
		if err != nil {
			idx.unreadable[set] = err
			continue
		}
		idx.add(r, recordKey{name: set.name, recType: set.recType, target: target})
	}
	return idx
}

func (i *index) add(r porkbun.Record, k recordKey) {
	i.byKey[k] = append(i.byKey[k], r.ID)
	sort.Strings(i.byKey[k])
	i.byID[r.ID] = r
	i.keyByID[r.ID] = k
	if i.byName[k.name] == nil {
		i.byName[k.name] = map[string]recordKey{}
	}
	i.byName[k.name][r.ID] = k
}

// checkExclusion refuses to create a record at a name that keeps another one of a
// type that excludes it. Left to Porkbun, each attempt would cost four requests
// and write an ownership record only to remove it, on every cycle. It is a lasting
// state with policy=upsert-only: ExternalDNS then asks for the new record type but
// not for the removal of the old one.
func (p *Provider) checkExclusion(changes *plan.Changes, idx *index) error {
	creates, _ := splitOwnership(changes.Create)
	if len(creates) == 0 {
		return nil
	}
	// Records that the same batch replaces, or that already are what it wants.
	settled := map[string]struct{}{}
	for _, eps := range [][]*endpoint.Endpoint{changes.Delete, creates} {
		for _, ep := range eps {
			for _, target := range ep.Targets {
				for _, id := range idx.match(ep.DNSName, ep.RecordType, target) {
					settled[id] = struct{}{}
				}
			}
		}
	}
	for _, ep := range creates {
		in, err := p.recordInput(ep, ep.Targets[0])
		if err != nil {
			return err
		}
		if foreign, ok := idx.foreign[ep.DNSName]; ok && excludes(in.Type, foreign) {
			return validationErrorf("Porkbun does not accept a new %s record beside the %s record at %s", in.Type, foreign, ep.DNSName)
		}
		for set := range idx.unreadable {
			if set.name == ep.DNSName && excludes(in.Type, set.recType) {
				return validationErrorf("Porkbun does not accept a new %s record beside the %s record at %s, which this provider cannot read", in.Type, set.recType, ep.DNSName)
			}
		}
		for id := range idx.byName[ep.DNSName] {
			if _, ok := settled[id]; ok {
				continue
			}
			// The type at Porkbun matters: ExternalDNS sees an ALIAS as a CNAME.
			if existing := strings.ToUpper(strings.TrimSpace(idx.byID[id].Type)); excludes(in.Type, existing) {
				return validationErrorf("Porkbun does not accept a new %s record beside the %s record at %s, which this plan does not remove", in.Type, existing, ep.DNSName)
			}
		}
	}
	return nil
}

// checkReadable refuses to touch a set that holds a record this provider cannot
// read. Records leaves such a record out, so the plan does not know about it.
func (i *index) checkReadable(changes *plan.Changes) error {
	for _, ep := range allEndpoints(changes) {
		if err, ok := i.unreadable[recordSet{ep.DNSName, ep.RecordType}]; ok {
			return fmt.Errorf("the zone holds a record this provider cannot read: %w", err)
		}
	}
	return nil
}

// zoneView lists the records of every DNS name in the zone, to tell whether a
// name has changed between two reads. It covers all record types, managed or not,
// and tells a record from a later one with the same content. TTLs are left out: a
// plan does no harm if only those have changed.
type zoneView map[string][]string

func viewOf(records []porkbun.Record) zoneView {
	lines := zoneView{}
	for _, r := range records {
		name := canonicalDNSName(r.Name)
		content := r.Content
		if r.Prio != "" && r.Prio != "0" {
			content = r.Prio + " " + content
		}
		lines[name] = append(lines[name], fmt.Sprintf("%s %s (#%s)", r.Type, content, r.ID))
	}
	for _, of := range lines {
		sort.Strings(of)
	}
	return lines
}

// drift is what has changed in the zone since ExternalDNS read it. The view
// behind a plan can be a minute old or more, long enough for a person or another
// controller to step in. Acting on it could then delete or adopt a record that is
// not ExternalDNS's. A name that has changed is planned again from a fresh read
// in the next cycle, so this only ever delays a change.
//
// It cannot see a change made after the read. Porkbun has no conditional write
// that would close that gap.
type drift struct {
	seen, now zoneView
	texts     []string // names whose TXT records differ
	skipped   bool     // no read before this batch, but there was one before the last
}

// compareViews returns the drift between two reads. seen is nil if ExternalDNS
// has not read the zone since the last batch.
func compareViews(seen, now zoneView) *drift {
	d := &drift{seen: seen, now: now}
	texts := func(lines []string) []string {
		return slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return !strings.HasPrefix(line, "TXT ") })
	}
	for _, views := range [][2]zoneView{{seen, now}, {now, seen}} {
		for name, lines := range views[0] {
			if !slices.Equal(texts(lines), texts(views[1][name])) && !slices.Contains(d.texts, name) {
				d.texts = append(d.texts, name)
			}
		}
	}
	return d
}

func (d *drift) check(changes *plan.Changes, idx *index) error {
	primaries, ownership := splitOwnership(changes.Create)
	if d.seen == nil {
		// The TXT registry reads the zone before every batch, so this happens once,
		// when the webhook has restarted in between. The CRD registry reads it only
		// after a batch that has succeeded. It has no ownership records at all, so
		// nothing can be gone, and waiting for a read would never end.
		if d.skipped && len(primaries) > len(ownership) {
			return errors.New("ExternalDNS has not read the zone since its last change, so an ownership record that it counts on may be gone")
		}
		return idx.checkClaims(changes)
	}
	for _, ep := range allEndpoints(changes) {
		if before, after := d.seen[ep.DNSName], d.now[ep.DNSName]; !slices.Equal(before, after) {
			return fmt.Errorf("%s changed after ExternalDNS read it, from %q to %q", ep.DNSName, before, after)
		}
	}
	if len(primaries) == 0 {
		return nil
	}
	// Whether ExternalDNS may create a record also depends on ownership records
	// that the plan does not mention: those for the name's other record types, and
	// those it leaves out because they exist. The user's prefix or suffix decides
	// what they are called, but they contain the first label of the name that they
	// protect. That of a wildcard name is replaced.
	first, parent, _ := strings.Cut(primaries[0].DNSName, ".")
	for _, name := range d.texts {
		head, sameParent := strings.CutSuffix(name, "."+parent)
		if sameParent && (first == "*" || strings.Contains(head, first)) {
			return fmt.Errorf("the TXT record %s, which may be an ownership record of this name, changed after ExternalDNS read it", name)
		}
	}
	return nil
}

func (i *index) match(name, recType, target string) []string {
	k := recordKey{canonicalDNSName(name), strings.ToUpper(strings.TrimSpace(recType)), target}
	return append([]string(nil), i.byKey[k]...)
}

func (i *index) remove(id string) {
	k, ok := i.keyByID[id]
	if !ok {
		return
	}
	ids := i.byKey[k]
	for pos, candidate := range ids {
		if candidate == id {
			ids = append(ids[:pos], ids[pos+1:]...)
			break
		}
	}
	if len(ids) == 0 {
		delete(i.byKey, k)
	} else {
		i.byKey[k] = ids
	}
	delete(i.byID, id)
	delete(i.keyByID, id)
	delete(i.byName[k.name], id)
}

func (i *index) replace(id, name string, in porkbun.RecordInput) error {
	i.remove(id)
	r := porkbun.Record{
		ID: id, Name: canonicalDNSName(name), Type: in.Type,
		Content: in.Content, TTL: in.TTL, Prio: in.Prio,
	}
	viewType, target, err := recordToEndpointTarget(r)
	if err != nil {
		return err
	}
	i.add(r, recordKey{name: r.Name, recType: viewType, target: target})
	return nil
}

// ----- caching -----

type recordCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	records []porkbun.Record
	read    time.Time // zero if there is nothing to use
}

func newRecordCache(ttl time.Duration) *recordCache { return &recordCache{ttl: ttl} }

// get returns the cached records unless they are older than maxAge or the TTL.
func (c *recordCache) get(maxAge time.Duration) ([]porkbun.Record, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read.IsZero() || time.Since(c.read) >= min(maxAge, c.ttl) {
		return nil, false
	}
	return c.records, true
}

func (c *recordCache) set(records []porkbun.Record) {
	if c == nil || c.ttl == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = records
	c.read = time.Now()
}

func (c *recordCache) invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records, c.read = nil, time.Time{}
}

// opLock is a mutex that can be waited for with a deadline.
type opLock chan struct{}

func (l opLock) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l opLock) tryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l opLock) unlock() { <-l }

// onceSet remembers what has been logged already. Its keys come from Kubernetes
// objects and from Porkbun, so it starts over when there are too many of them.
type onceSet struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

const onceSetLimit = 1000

// first reports whether key is new.
func (s *onceSet) first(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[key]; ok {
		return false
	}
	if s.seen == nil || len(s.seen) >= onceSetLimit {
		s.seen = map[string]struct{}{}
	}
	s.seen[key] = struct{}{}
	return true
}
