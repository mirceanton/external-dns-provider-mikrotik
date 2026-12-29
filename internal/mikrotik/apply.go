package mikrotik

import (
	"context"
	"fmt"
	"strings"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"
)

const (
	actionCreate = "create"
	actionDelete = "delete"
	actionUpdate = "update"
)

// applyError is returned when a batch of changes was only partially applied.
type applyError struct {
	failed    []error
	skipped   []string
	succeeded []string
	cancelled error // set when the batch was cut short because its context ended
}

func (e *applyError) Error() string {
	failed := make([]string, 0, len(e.failed))
	for _, err := range e.failed {
		failed = append(failed, err.Error())
	}

	total := len(e.failed) + len(e.skipped) + len(e.succeeded)
	message := fmt.Sprintf("%d of %d changes failed: [%s]; skipped: [%s]; succeeded: [%s]",
		len(e.failed), total, strings.Join(failed, ", "), strings.Join(e.skipped, ", "), strings.Join(e.succeeded, ", "))
	if e.cancelled != nil {
		message = fmt.Sprintf("stopped applying changes: %v: %s", e.cancelled, message)
	}
	return message
}

func (e *applyError) Unwrap() []error {
	if e.cancelled != nil {
		return append([]error{e.cancelled}, e.failed...)
	}
	return e.failed
}

// changeBatch applies changes one by one and keeps track of their outcome.
// Changes only wait for the ones applied before them, so the order matters: deletes go before creates,
// ownership records are deleted or updated after deleting the records they belong to, and before creating them.
type changeBatch struct {
	result applyError
	// blocked holds the DNS names whose remaining creates and ownership changes must wait for the next sync.
	// Ownership records only tell the name of the record they belong to, not its type, so
	// different record types of the same name can't be told apart.
	blocked map[string]bool
}

// apply runs a single change, unless the context has ended or the change depends on one that failed.
func (b *changeBatch) apply(ctx context.Context, action string, ep *endpoint.Endpoint, change func(context.Context, *endpoint.Endpoint) error) {
	description := fmt.Sprintf("%s %s %s", action, ep.RecordType, ep.DNSName)

	if err := ctx.Err(); err != nil {
		b.result.cancelled = err
		b.result.skipped = append(b.result.skipped, description)
		return
	}
	name := managedName(ep)
	if (action == actionCreate || isOwnershipRecord(ep)) && b.blocked[name] {
		log.Warnf("Skipping %s: another change for %s failed", description, name)
		b.result.skipped = append(b.result.skipped, description)
		return
	}

	if err := change(ctx, ep); err != nil {
		// Nothing depends on the creation of a regular record
		if action == actionDelete || isOwnershipRecord(ep) {
			b.blocked[name] = true
		}
		b.result.failed = append(b.result.failed, fmt.Errorf("%s: %w", description, err))
		return
	}
	b.result.succeeded = append(b.result.succeeded, description)
}

// err returns the combined outcome of the batch, or nil if all changes were applied.
func (b *changeBatch) err() error {
	if len(b.result.failed) == 0 && len(b.result.skipped) == 0 {
		return nil
	}
	return &b.result
}

// isOwnershipRecord tells the ownership records of the TXT registry apart from regular TXT records.
func isOwnershipRecord(ep *endpoint.Endpoint) bool {
	_, ok := ep.Labels[endpoint.OwnedRecordLabelKey]
	return ok
}

// splitOwnershipRecords separates regular records from the ownership records of the TXT registry.
func splitOwnershipRecords(endpoints []*endpoint.Endpoint) (records, ownershipRecords []*endpoint.Endpoint) {
	for _, ep := range endpoints {
		if isOwnershipRecord(ep) {
			ownershipRecords = append(ownershipRecords, ep)
		} else {
			records = append(records, ep)
		}
	}
	return records, ownershipRecords
}

// managedName returns the DNS name an endpoint is about: for ownership records, that of the record they belong to.
func managedName(ep *endpoint.Endpoint) string {
	if isOwnershipRecord(ep) {
		return ep.Labels[endpoint.OwnedRecordLabelKey]
	}
	return ep.DNSName
}
