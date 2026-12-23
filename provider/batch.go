package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"

	"github.com/mattgmoser/external-dns-porkbun-webhook/porkbun"
)

// maxHeldNamesInError bounds HeldError's text. Every held name is also logged
// on its own line, so nothing is lost by shortening the summary.
const maxHeldNamesInError = 5

// HeldName is one DNS name that ApplyChanges left alone, and why.
type HeldName struct {
	Name string
	Err  error
}

// HeldError reports the names ApplyChanges did not finish because their own
// changes are invalid or because Porkbun rejected them. Every other name in
// the batch was applied. ExternalDNS sends a held name again on its next
// reconciliation, so callers should treat this as a retryable failure: a fatal
// one would stop DNS sync for every name because of a single bad one.
type HeldError struct {
	Names []HeldName
}

func (e *HeldError) Error() string {
	if e == nil || len(e.Names) == 0 {
		return "no names were held"
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%d name(s) not applied: ", len(e.Names))
	for i, held := range e.Names {
		if i == maxHeldNamesInError {
			fmt.Fprintf(&text, "; and %d more", len(e.Names)-i)
			break
		}
		if i > 0 {
			text.WriteString("; ")
		}
		fmt.Fprintf(&text, "%s: %v", held.Name, held.Err)
	}
	return text.String()
}

// Unwrap exposes the reason each name was held.
func (e *HeldError) Unwrap() []error {
	if e == nil {
		return nil
	}
	reasons := make([]error, 0, len(e.Names))
	for _, held := range e.Names {
		reasons = append(reasons, held.Err)
	}
	return reasons
}

// nameBatch is the part of a batch that concerns one DNS name: the endpoints
// with that name and the ownership TXT records the registry generated for them.
type nameBatch struct {
	name    string // as plannerKey gives it
	changes plan.Changes
	err     error // why the name must be left alone, if it must
}

// hold leaves the name alone for this cycle. The first reason counts.
func (b *nameBatch) hold(err error) {
	if b.err != nil {
		return
	}
	b.err = err
	log.WithFields(log.Fields{"name": b.name, "resource": b.resource()}).WithError(err).
		Error("name not applied; other names are unaffected")
}

// ready returns the batches that are not held.
func ready(batches []*nameBatch) []*nameBatch {
	return slices.DeleteFunc(slices.Clone(batches), func(b *nameBatch) bool { return b.err != nil })
}

// allEndpoints returns every endpoint of a plan.
func allEndpoints(changes *plan.Changes) []*endpoint.Endpoint {
	return slices.Concat(changes.Delete, changes.UpdateOld, changes.UpdateNew, changes.Create)
}

// resource names the Kubernetes object behind the changes, such as
// ingress/team-a/shop, so that a log line leads to what has to be fixed. It is
// empty if ExternalDNS did not say.
func (b *nameBatch) resource() string {
	for _, eps := range [][]*endpoint.Endpoint{b.changes.Create, b.changes.UpdateNew, b.changes.Delete} {
		for _, ep := range eps {
			if resource := ep.Labels[endpoint.ResourceLabelKey]; resource != "" {
				return resource
			}
		}
	}
	return ""
}

// changedName returns the DNS name an endpoint's change belongs to, in the form
// ExternalDNS compares names in. Two spellings that it takes for the same name
// must end up in the same batch: it may plan a change of one into the other as a
// delete plus a create. An ownership TXT belongs to the name it protects.
func changedName(ep *endpoint.Endpoint) string {
	if isRegistryOwnershipTXT(ep) {
		return plannerKey(ep.Labels[endpoint.OwnedRecordLabelKey])
	}
	return plannerKey(ep.DNSName)
}

// splitByName divides a batch into one part per DNS name, then validates and
// canonicalizes each part before ApplyChanges makes any request. A name with an
// invalid endpoint is held as a whole, including its deletes: ExternalDNS plans
// a change of record type as a delete plus a create, so applying only the valid
// half would remove a live record and put nothing in its place.
//
// Only a batch whose changes cannot be told apart by name returns an error.
func (p *Provider) splitByName(changes *plan.Changes) ([]*nameBatch, error) {
	if changes == nil {
		return nil, validationErrorf("changes must not be nil")
	}
	if len(changes.UpdateOld) != len(changes.UpdateNew) {
		return nil, validationErrorf("updateOld and updateNew lengths differ (%d != %d)", len(changes.UpdateOld), len(changes.UpdateNew))
	}
	for _, list := range []struct {
		kind      string
		endpoints []*endpoint.Endpoint
	}{
		{"create", changes.Create},
		{"updateOld", changes.UpdateOld},
		{"updateNew", changes.UpdateNew},
		{"delete", changes.Delete},
	} {
		for i, ep := range list.endpoints {
			if ep == nil {
				return nil, validationErrorf("%s[%d]: endpoint must not be nil", list.kind, i)
			}
		}
	}

	var batches []*nameBatch
	byName := make(map[string]*nameBatch)
	batchFor := func(ep *endpoint.Endpoint) *nameBatch {
		name := changedName(ep)
		batch, ok := byName[name]
		if !ok {
			batch = &nameBatch{name: name}
			byName[name] = batch
			batches = append(batches, batch)
		}
		return batch
	}

	for i, ep := range changes.Delete {
		batch := batchFor(ep)
		batch.changes.Delete = append(batch.changes.Delete, ep)
		if err := p.validateEndpoint(ep, false); err != nil {
			batch.hold(validationErrorf("delete[%d]: %v", i, err))
		}
	}
	for i, oldEP := range changes.UpdateOld {
		newEP := changes.UpdateNew[i]
		oldBatch, batch := batchFor(oldEP), batchFor(newEP)
		batch.changes.UpdateOld = append(batch.changes.UpdateOld, oldEP)
		batch.changes.UpdateNew = append(batch.changes.UpdateNew, newEP)
		if err := p.validateEndpoint(oldEP, false); err != nil {
			batch.hold(validationErrorf("updateOld[%d]: %v", i, err))
		}
		if err := p.validateEndpoint(newEP, true); err != nil {
			batch.hold(validationErrorf("updateNew[%d]: %v", i, err))
		}
		if oldBatch != batch || oldEP.DNSName != newEP.DNSName || oldEP.RecordType != newEP.RecordType {
			err := validationErrorf("update[%d] changes identity from %s/%s to %s/%s", i, oldEP.DNSName, oldEP.RecordType, newEP.DNSName, newEP.RecordType)
			oldBatch.hold(err)
			batch.hold(err)
		}
	}
	for i, ep := range changes.Create {
		batch := batchFor(ep)
		batch.changes.Create = append(batch.changes.Create, ep)
		if err := p.validateEndpoint(ep, true); err != nil {
			batch.hold(validationErrorf("create[%d]: %v", i, err))
		}
	}

	for _, batch := range batches {
		if batch.err != nil {
			continue
		}
		// ExternalDNS plans this as an update. Carried out as it stands, the delete
		// would take away what the create has just confirmed.
		for _, old := range batch.changes.Delete {
			for _, ep := range batch.changes.Create {
				if old.DNSName == ep.DNSName && old.RecordType == ep.RecordType {
					batch.hold(validationErrorf("the plan both deletes and creates %s/%s", ep.DNSName, ep.RecordType))
				}
			}
		}
		if err := validateRegistryCreateLayout(batch.changes.Create); err != nil {
			batch.hold(validationErrorf("create layout: %v", err))
		}
		if _, _, err := registryDeletePairs(batch.changes.Delete); err != nil {
			batch.hold(validationErrorf("delete layout: %v", err))
		}
		if _, _, err := registryUpdatePairs(batch.changes.UpdateOld, batch.changes.UpdateNew); err != nil {
			batch.hold(validationErrorf("update layout: %v", err))
		}
	}
	return batches, nil
}

// limitDeletes holds every name that a batch would remove if there are more of
// them than allowed. Under policy=sync ExternalDNS deletes whatever its sources
// no longer mention, so an ingress controller that restarts and briefly reports
// no addresses, or a changed annotation prefix, can plan the removal of every
// record at once.
func limitDeletes(batches []*nameBatch, limit int, idx *index) {
	if limit <= 0 {
		return
	}
	removed := slices.DeleteFunc(ready(batches), func(b *nameBatch) bool { return !b.removesName(idx) })
	if len(removed) <= limit {
		return
	}
	for _, batch := range removed {
		batch.hold(fmt.Errorf("not deleted: this plan removes %d names and MAX_DELETES is %d", len(removed), limit))
	}
}

// removesName reports whether a batch takes a name's last address away or, if it
// has none, its last record. A name that loses only its AAAA record is still there.
func (b *nameBatch) removesName(idx *index) bool {
	deletes, _ := splitOwnership(b.changes.Delete)
	if len(deletes) == 0 {
		return false
	}
	going := map[recordKey]bool{}
	for _, ep := range deletes {
		for _, target := range ep.Targets {
			going[recordKey{ep.DNSName, ep.RecordType, target}] = true
		}
	}
	hadAddress, hasAddress, hasRecord := false, false, false
	for _, k := range idx.byName[deletes[0].DNSName] {
		hadAddress = hadAddress || isAddress(k.recType)
		hasAddress = hasAddress || isAddress(k.recType) && !going[k]
		hasRecord = hasRecord || !going[k]
	}
	creates, _ := splitOwnership(b.changes.Create)
	for _, ep := range creates {
		hasAddress = hasAddress || isAddress(ep.RecordType)
		hasRecord = true
	}
	if hadAddress {
		return !hasAddress
	}
	return !hasRecord
}

// takeTurns puts names in an order in which the Kubernetes objects behind them
// alternate. A large batch does not fit into one deadline, and the order that
// ExternalDNS sends is random. One Ingress with thousands of host names would
// otherwise leave next to nothing of each cycle for the others.
func takeTurns(batches []*nameBatch) []*nameBatch {
	turn := make(map[*nameBatch]int, len(batches))
	taken := map[string]int{}
	for _, b := range batches {
		if resource := b.resource(); resource != "" {
			turn[b] = taken[resource]
			taken[resource]++
		}
	}
	slices.SortStableFunc(batches, func(a, b *nameBatch) int { return turn[a] - turn[b] })
	return batches
}

// batchWideCodes are Porkbun errors about the key, the account or the zone that
// it can report with the same HTTP status as an error about one record.
var batchWideCodes = map[string]bool{
	"INVALID_API_KEYS_001":          true,
	"API_KEY_REQUIRED":              true,
	"INVALID_TOKEN":                 true,
	"INVALID_USER":                  true,
	"IP_NOT_ALLOWED":                true,
	"INSUFFICIENT_SCOPE":            true,
	"ACCOUNT_VERIFICATION_REQUIRED": true,
	"API_ACCESS_DISABLED":           true,
	"DOMAIN_NOT_ALLOWED":            true,
	"DOMAIN_NOT_ACTIVE":             true,
	"DOMAIN_NOT_FOUND":              true,
	"INVALID_DOMAIN":                true,
}

// rejectsOneName reports whether err concerns only the records being written,
// so the rest of the batch can still go ahead. It is deliberately narrow. A
// timeout, an unreachable or overloaded Porkbun and refused credentials would
// meet every later name as well, so those stop the batch, as does anything
// unrecognized.
func rejectsOneName(err error) bool {
	var several interface{ Unwrap() []error }
	if errors.As(err, &several) {
		// A refusal, and what went wrong while it was dealt with.
		return !slices.ContainsFunc(several.Unwrap(), func(err error) bool { return !rejectsOneName(err) })
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var validationErr *ValidationError
	if errors.As(err, &validationErr) {
		return true
	}
	var apiErr *porkbun.APIError
	if !errors.As(err, &apiErr) || apiErr.Retryable || batchWideCodes[apiErr.Code] {
		return false
	}
	if apiErr.Code == "LOGIN_EMAIL_PROTECTED" {
		// A restricted key may not touch the host that receives mail for the
		// account's login address. Porkbun answers 403, but only that name is off
		// limits.
		return true
	}
	return apiErr.HTTPStatus != http.StatusUnauthorized &&
		apiErr.HTTPStatus != http.StatusForbidden &&
		apiErr.HTTPStatus < http.StatusInternalServerError
}
