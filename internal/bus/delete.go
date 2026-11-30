package bus

import (
	"context"
	"fmt"
)

// MaxDeleteBatch is the most messages one DLQ Delete call removes. Kept
// separate from MaxBatch and sized from real Azure Service Bus measurements
// in docs/spike-bulk-sizing.md (75 settles in ~6.0s with ~14.0s headroom
// before LockMargin on a 30s lock, matching MaxBatch's safety margin).
const MaxDeleteBatch = 75

// DeleteItem is one message of a DLQ Delete.
type DeleteItem struct {
	SequenceNumber int64
	// Index is the message's row in the peeked list; the largest sets the
	// batch's scan limit.
	Index int
}

// DeleteRequest asks to permanently delete one or more messages of one DLQ
// in one call: one peek-lock receiver, one scan for all of them, then
// complete each in turn (ADR 0002: no ReceiveAndDelete).
type DeleteRequest struct {
	Namespace Namespace
	Entity    Entity
	// SubQueue must be DeadLetter; anything else is refused.
	SubQueue SubQueue
	Items    []DeleteItem
}

// DeletePlanItem is the pre-check of one item, in request order.
type DeletePlanItem struct {
	SequenceNumber int64
	Found          bool
	Message        Message
}

// DeletePlan is what the delete confirm popup shows: the source label,
// scan limit/cost, warnings, and optional pre-checked items (populated by
// PlanDelete; nil for guard-only plans from PlanDeleteGuard).
type DeletePlan struct {
	Source    string // "orders/$DLQ"
	ScanLimit int
	// ScanCost describes the DeliveryCount cost of the by-sequence scan.
	ScanCost string
	// Warnings about the deletion (permanent removal).
	Warnings []string
	// Items holds the pre-check of each item in request order; nil when
	// planned via PlanDeleteGuard.
	Items []DeletePlanItem
}

// DeleteItemResult is the outcome of one item in a DLQ Delete. Skipped,
// when set, says why the item was not attempted (the batch stopped before
// it); nothing changed for it and Outcome is not set.
type DeleteItemResult struct {
	SequenceNumber int64
	MessageID      string
	Outcome        Outcome
	// NotFound says which NotFound this is; only set with Outcome NotFound.
	NotFound NotFoundCause
	// Detail is a short, single-line reason for the outcome; the full error
	// is in Err and DeleteResult.Log.
	Detail string
	// Err is the underlying completion error when Complete fails.
	Err     error
	Skipped string
}

// DeleteResult reports a DLQ Delete.
type DeleteResult struct {
	Source string             // "orders/$DLQ"
	Items  []DeleteItemResult // one per request item, in request order
	// Stopped is the sequence number whose LockLost or CompleteFailed
	// stopped the batch; zero when it ran to the end.
	Stopped int64
	// Locked is the number of messages the scan locked, the matches
	// included.
	Locked        int
	AbandonErrors []AbandonError
	// Log holds one line per state-changing broker call, in order.
	Log []LogLine
}

// BatchDeleter permanently deletes dead-letter messages via peek-lock scan
// and complete, without sending any copy.
type BatchDeleter interface {
	PlanDelete(ctx context.Context, req DeleteRequest) (DeletePlan, error)
	PlanDeleteGuard(ctx context.Context, ns Namespace, entity Entity, sub SubQueue, maxIndex int) (DeletePlan, error)
	DeleteBatch(ctx context.Context, req DeleteRequest) (DeleteResult, error)
}

var _ BatchDeleter = (*Service)(nil)

func (req DeleteRequest) op() string {
	return fmt.Sprintf("delete %s, %d message%s", sourceLabel(req.Entity), len(req.Items), plural(len(req.Items)))
}

// check refuses a delete on a non-DLQ subqueue, or a batch that is empty,
// over limit, or lists a sequence number twice.
func (req DeleteRequest) check(limit int) error {
	if req.SubQueue != DeadLetter {
		return refused(req.op(), "delete only from a dead-letter queue")
	}
	if len(req.Items) == 0 {
		return refused(req.op(), "no messages selected")
	}
	if len(req.Items) > limit {
		return refused(req.op(), "at most %d messages per delete", limit)
	}
	seen := make(map[int64]bool, len(req.Items))
	for _, it := range req.Items {
		if seen[it.SequenceNumber] {
			return refused(req.op(), "seq %d is listed twice", it.SequenceNumber)
		}
		seen[it.SequenceNumber] = true
	}
	return nil
}

func (req DeleteRequest) maxIndex() int {
	m := 0
	for _, it := range req.Items {
		m = max(m, it.Index)
	}
	return m
}

func deletePlanBase(entity Entity, maxIndex int) DeletePlan {
	limit := ScanLimit(maxIndex)
	return DeletePlan{
		Source:    sourceLabel(entity),
		ScanLimit: limit,
		ScanCost:  scanCost(limit),
		Warnings: []string{
			"permanent: completed messages are removed from the DLQ and cannot be undone",
		},
	}
}

// PlanDeleteGuard implements BatchDeleter: runs only the subqueue guard and
// builds a DeletePlan without per-message peeks or taking any lock, for large
// multi-chunk selections.
func (s *Service) PlanDeleteGuard(_ context.Context, _ Namespace, entity Entity, sub SubQueue, maxIndex int) (DeletePlan, error) {
	p := deletePlanBase(entity, maxIndex)
	if sub != DeadLetter {
		return p, refused("delete "+sourceLabel(entity), "delete only from a dead-letter queue")
	}
	return p, nil
}

// PlanDelete implements BatchDeleter: validates the request and pre-checks
// each item via peek without taking a lock. Unsupported messages are allowed
// because deletion sends no copy.
func (s *Service) PlanDelete(ctx context.Context, req DeleteRequest) (DeletePlan, error) {
	if err := req.check(s.deleteBatchLimit()); err != nil {
		return DeletePlan{}, err
	}
	p := deletePlanBase(req.Entity, req.maxIndex())
	for _, it := range req.Items {
		r := RepairRequest{
			Namespace: req.Namespace, Entity: req.Entity, SubQueue: DeadLetter,
			SequenceNumber: it.SequenceNumber, Index: it.Index,
		}
		msg, found, err := s.precheck(ctx, r)
		if err != nil {
			return p, err
		}
		p.Items = append(p.Items, DeletePlanItem{SequenceNumber: it.SequenceNumber, Found: found, Message: msg})
	}
	return p, nil
}

// precheckDeleteItems pre-checks every item into items: one already gone is
// NotFound (NotFoundGone). Unsupported messages are kept because delete sends
// no copy. It returns the sequence numbers left to scan for and the highest
// row index among them.
func (s *Service) precheckDeleteItems(ctx context.Context, req DeleteRequest, items []DeleteItemResult) (want map[int64]bool, maxIndex int, err error) {
	want = map[int64]bool{}
	for i, it := range req.Items {
		r := RepairRequest{
			Namespace: req.Namespace, Entity: req.Entity, SubQueue: DeadLetter,
			SequenceNumber: it.SequenceNumber, Index: it.Index,
		}
		_, found, err := s.precheck(ctx, r)
		if err != nil {
			return nil, 0, err
		}
		if !found {
			items[i].Outcome = NotFound
			items[i].NotFound = NotFoundGone
			items[i].Detail = "already gone (nothing locked)"
			continue
		}
		want[it.SequenceNumber] = true
		maxIndex = max(maxIndex, it.Index)
	}
	return want, maxIndex, nil
}

// deleteOne completes m on rcv and records the outcome into ir. Lock expiry
// or caller cancellation before complete abandons m and records LockLost.
func (s *Service) deleteOne(ctx context.Context, rcv DeadLetterReceiver, sink *RepairResult, m Locked, ir *DeleteItemResult) {
	ir.MessageID = m.MessageID()
	if !s.lockValid(m) {
		s.abandon(ctx, rcv, sink, []Locked{m})
		ir.Outcome = LockLost
		ir.Detail = "lock on the message expires too soon to complete"
		return
	}
	if ctx.Err() != nil {
		s.abandon(ctx, rcv, sink, []Locked{m})
		ir.Outcome = LockLost
		ir.Detail = "the call ran out of time before the complete"
		return
	}
	if err := s.complete(ctx, rcv, sink, m); err != nil {
		ir.Err = err
		ir.Detail = shortDetail(err)
		if KindOf(err) == ErrLockLost {
			ir.Outcome = LockLost
		} else {
			ir.Outcome = CompleteFailed
		}
		return
	}
	ir.Outcome = Deleted
}

// deleteMatched completes each matched item in request order, stopping on the
// first LockLost or CompleteFailed and returning any remaining locked matches
// to abandon.
func (s *Service) deleteMatched(ctx context.Context, rcv DeadLetterReceiver, req DeleteRequest, want map[int64]bool, matches map[int64]Locked, stop string, sink *RepairResult, res *DeleteResult) []Locked {
	var leftover []Locked
	var stoppedBy Outcome
	for i, it := range req.Items {
		if !want[it.SequenceNumber] {
			continue
		}
		ir := &res.Items[i]
		m := matches[it.SequenceNumber]
		if m == nil {
			ir.Outcome, ir.NotFound, ir.Detail = NotFound, NotFoundScan, stop
			continue
		}
		if res.Stopped != 0 {
			ir.MessageID = m.MessageID()
			ir.Skipped = fmt.Sprintf("not attempted: the batch stopped after the %s of seq %d", stoppedBy, res.Stopped)
			leftover = append(leftover, m)
			continue
		}
		s.deleteOne(ctx, rcv, sink, m, ir)
		if ir.Outcome == LockLost || ir.Outcome == CompleteFailed {
			res.Stopped, stoppedBy = it.SequenceNumber, ir.Outcome
		}
	}
	return leftover
}

// DeleteBatch implements BatchDeleter: pre-checks each item, runs one
// peek-lock scan for all remaining items, then completes each matched item in
// request order without sending anything. NotFound items allow the batch to
// continue; LockLost or CompleteFailed stops the batch and abandons all
// remaining locked matches (which are reported as Skipped). A non-nil error
// means nothing was completed.
func (s *Service) DeleteBatch(ctx context.Context, req DeleteRequest) (res DeleteResult, err error) {
	src := sourceLabel(req.Entity)
	res.Source = src
	res.Items = make([]DeleteItemResult, len(req.Items))
	for i, it := range req.Items {
		res.Items[i].SequenceNumber = it.SequenceNumber
	}
	if err := req.check(s.deleteBatchLimit()); err != nil {
		return res, err
	}
	sink := &RepairResult{Source: src}
	defer func() {
		res.Log, res.AbandonErrors, res.Locked = sink.Log, sink.AbandonErrors, sink.Locked
	}()

	want, maxIndex, err := s.precheckDeleteItems(ctx, req, res.Items)
	if err != nil || len(want) == 0 {
		return res, err
	}

	r0 := RepairRequest{Namespace: req.Namespace, Entity: req.Entity, SubQueue: req.SubQueue}
	err = s.withReceiver(ctx, r0, sink, func(rcv DeadLetterReceiver) error {
		matches, stop, err := s.scan(ctx, rcv, want, ScanLimit(maxIndex), sink)
		if err != nil {
			return err
		}
		leftover := s.deleteMatched(ctx, rcv, req, want, matches, stop, sink, &res)
		s.abandon(ctx, rcv, sink, leftover)
		return nil
	})
	return res, err
}
