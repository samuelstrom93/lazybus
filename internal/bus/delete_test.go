package bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockDriver is a scripted Driver for unit-testing Service delete and
// guard-only planning paths without touching Azure or fake.
type mockDriver struct {
	mu          sync.Mutex
	dlq         map[int64]Message
	peekErr     error
	peekCalls   []PeekRequest
	targetInfo  TargetInfo
	targetErr   error
	targetCalls int
	rcv         DeadLetterReceiver
	rcvErr      error
	rcvCalls    int
	sendCalls   int
}

func (d *mockDriver) Peek(_ context.Context, req PeekRequest) ([]Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.peekCalls = append(d.peekCalls, req)
	if d.peekErr != nil {
		return nil, d.peekErr
	}
	if m, ok := d.dlq[req.FromSequence]; ok {
		return []Message{m}, nil
	}
	return nil, nil
}

func (d *mockDriver) TargetInfo(_ context.Context, _ Namespace, _ Target) (TargetInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.targetCalls++
	return d.targetInfo, d.targetErr
}

func (d *mockDriver) DeadLetterReceiver(_ context.Context, _ Namespace, _ Entity) (DeadLetterReceiver, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rcvCalls++
	if d.rcvErr != nil {
		return nil, d.rcvErr
	}
	return d.rcv, nil
}

func (d *mockDriver) Send(_ context.Context, _ Namespace, _ Target, _ Locked, _ string, _ Edits) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sendCalls++
	return true, errors.New("unexpected Send during delete")
}

// deleteRcv extends scriptRcv with scripted Complete and Abandon behavior.
type deleteRcv struct {
	script      []func(ctx context.Context, max int) ([]Locked, error)
	completeFn  func(ctx context.Context, m Locked) error
	abandonErrs map[int64]error
	closeErr    error

	mu        sync.Mutex
	maxes     []int
	completed []int64
	abandoned []int64
	closed    bool
}

func (r *deleteRcv) Receive(ctx context.Context, max int) ([]Locked, error) {
	r.mu.Lock()
	i := len(r.maxes)
	r.maxes = append(r.maxes, max)
	r.mu.Unlock()
	if i >= len(r.script) {
		return nil, nil
	}
	return r.script[i](ctx, max)
}

func (r *deleteRcv) Abandon(_ context.Context, m Locked) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	seq := m.SequenceNumber()
	if err := r.abandonErrs[seq]; err != nil {
		return err
	}
	r.abandoned = append(r.abandoned, seq)
	return nil
}

func (r *deleteRcv) Complete(ctx context.Context, m Locked) error {
	if r.completeFn != nil {
		if err := r.completeFn(ctx, m); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.completed = append(r.completed, m.SequenceNumber())
	return nil
}

func (r *deleteRcv) Close(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.closeErr
}

var (
	delNS    = Namespace{Name: "sb-test", FQDN: "sb-test.servicebus.windows.net"}
	delQueue = Entity{Path: "orders", Kind: KindQueue}
	delSub   = Entity{Path: "events/billing", Kind: KindSubscription}
)

func dlqMap(from, to int64) map[int64]Message {
	m := make(map[int64]Message, to-from+1)
	for seq := from; seq <= to; seq++ {
		m[seq] = Message{SequenceNumber: seq, MessageID: fmt.Sprintf("id-%d", seq)}
	}
	return m
}

func delReq(items ...DeleteItem) DeleteRequest {
	return DeleteRequest{Namespace: delNS, Entity: delQueue, SubQueue: DeadLetter, Items: items}
}

func TestOutcomeAndErrorKindStrings(t *testing.T) {
	if got := Deleted.String(); got != "Deleted" {
		t.Errorf("Deleted.String() = %q, want Deleted", got)
	}
	if got := CompleteFailed.String(); got != "CompleteFailed" {
		t.Errorf("CompleteFailed.String() = %q, want CompleteFailed", got)
	}
	if got := ErrLockLost.String(); got != "lock lost" {
		t.Errorf("ErrLockLost.String() = %q, want %q", got, "lock lost")
	}
}

func TestDeleteSingleAndBulkInRequestOrder(t *testing.T) {
	now := scanT0
	rcv := &deleteRcv{
		script: []func(context.Context, int) ([]Locked, error){deliver(msgs(1, 10)...)},
	}
	drv := &mockDriver{dlq: dlqMap(1, 10), rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	// Single delete.
	single, err := svc.DeleteBatch(context.Background(), delReq(DeleteItem{SequenceNumber: 4, Index: 3}))
	if err != nil {
		t.Fatalf("single delete err: %v", err)
	}
	if single.Source != "orders/$DLQ" || single.Stopped != 0 || single.Locked != 10 || len(single.AbandonErrors) != 0 {
		t.Fatalf("single meta: %+v", single)
	}
	if len(single.Items) != 1 || single.Items[0].Outcome != Deleted || single.Items[0].SequenceNumber != 4 || single.Items[0].MessageID != "id-4" || single.Items[0].Skipped != "" {
		t.Fatalf("single item: %+v", single.Items)
	}
	if !slices.Equal(rcv.completed, []int64{4}) || len(rcv.abandoned) != 9 || !rcv.closed || drv.sendCalls != 0 {
		t.Fatalf("completed %v abandoned %v closed %v sends %d", rcv.completed, rcv.abandoned, rcv.closed, drv.sendCalls)
	}

	// Bulk delete in non-ascending request order: [7, 2, 5].
	rcv2 := &deleteRcv{
		script: []func(context.Context, int) ([]Locked, error){deliver(msgs(1, 10)...)},
	}
	drv.rcv = rcv2
	res, err := svc.DeleteBatch(context.Background(), delReq(
		DeleteItem{SequenceNumber: 7, Index: 6},
		DeleteItem{SequenceNumber: 2, Index: 1},
		DeleteItem{SequenceNumber: 5, Index: 4},
	))
	if err != nil {
		t.Fatalf("bulk delete err: %v", err)
	}
	if res.Stopped != 0 || res.Locked != 10 || len(res.AbandonErrors) != 0 {
		t.Fatalf("bulk meta: %+v", res)
	}
	if !slices.Equal(rcv2.completed, []int64{7, 2, 5}) {
		t.Fatalf("completed order = %v, want [7 2 5]", rcv2.completed)
	}
	for i, seq := range []int64{7, 2, 5} {
		it := res.Items[i]
		if it.SequenceNumber != seq || it.Outcome != Deleted || it.MessageID != fmt.Sprintf("id-%d", seq) || it.Skipped != "" {
			t.Errorf("item %d = %+v", i, it)
		}
	}
	if drv.sendCalls != 0 {
		t.Fatalf("Send called %d times during delete", drv.sendCalls)
	}
	// Verify log records receive, abandon of non-matches, then each complete in order.
	wantLog := []string{
		"receive (peek-lock) orders/$DLQ → locked seq 1-10",
		"abandon orders/$DLQ seq 1,3-4,6,8-10 → ok",
		"complete orders/$DLQ seq 7 → ok",
		"complete orders/$DLQ seq 2 → ok",
		"complete orders/$DLQ seq 5 → ok",
	}
	if len(res.Log) != len(wantLog) {
		t.Fatalf("log len %d != %d: %+v", len(res.Log), len(wantLog), res.Log)
	}
	for i, w := range wantLog {
		if res.Log[i].Text != w || res.Log[i].Err {
			t.Errorf("log[%d] = %+v, want %q (err=false)", i, res.Log[i], w)
		}
	}
}

func TestDeleteAllowsUnsupportedMessages(t *testing.T) {
	now := scanT0
	dlq := dlqMap(1, 5)
	m := dlq[3]
	m.Unsupported = "AMQP value body"
	dlq[3] = m

	rcv := &deleteRcv{script: []func(context.Context, int) ([]Locked, error){deliver(msgs(1, 5)...)}}
	drv := &mockDriver{dlq: dlq, rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	// PlanDelete accepts Unsupported without refusing it.
	plan, err := svc.PlanDelete(context.Background(), delReq(DeleteItem{SequenceNumber: 3, Index: 2}))
	if err != nil {
		t.Fatalf("PlanDelete unsupported err: %v", err)
	}
	if len(plan.Items) != 1 || !plan.Items[0].Found || plan.Items[0].Message.Unsupported != "AMQP value body" {
		t.Fatalf("PlanDelete items: %+v", plan.Items)
	}
	if drv.rcvCalls != 0 {
		t.Fatalf("PlanDelete opened receiver %d times", drv.rcvCalls)
	}

	// DeleteBatch completes Unsupported cleanly.
	res, err := svc.DeleteBatch(context.Background(), delReq(DeleteItem{SequenceNumber: 3, Index: 2}))
	if err != nil {
		t.Fatalf("DeleteBatch unsupported err: %v", err)
	}
	if res.Items[0].Outcome != Deleted || res.Items[0].Skipped != "" || !slices.Equal(rcv.completed, []int64{3}) {
		t.Fatalf("result %+v completed %v", res.Items[0], rcv.completed)
	}
}

func TestDeleteNotFoundContinuesBatch(t *testing.T) {
	now := scanT0
	// Seq 99 is missing in precheck (NotFoundGone).
	// Seq 80 is present in precheck but not reached by the scan (NotFoundScan).
	// Seq 2 and 6 are found and deleted.
	dlq := dlqMap(1, 10)
	dlq[80] = Message{SequenceNumber: 80, MessageID: "id-80"}
	rcv := &deleteRcv{script: []func(context.Context, int) ([]Locked, error){deliver(msgs(1, 10)...)}}
	drv := &mockDriver{dlq: dlq, rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	res, err := svc.DeleteBatch(context.Background(), delReq(
		DeleteItem{SequenceNumber: 99, Index: 200}, // gone; high index must not inflate scan limit
		DeleteItem{SequenceNumber: 2, Index: 1},
		DeleteItem{SequenceNumber: 80, Index: 0},
		DeleteItem{SequenceNumber: 6, Index: 5},
	))
	if err != nil {
		t.Fatalf("DeleteBatch err: %v", err)
	}
	if res.Stopped != 0 {
		t.Fatalf("Stopped = %d, want 0 (NotFound must continue)", res.Stopped)
	}
	if r := res.Items[0]; r.Outcome != NotFound || r.NotFound != NotFoundGone || r.Detail != "already gone (nothing locked)" {
		t.Errorf("item 0 (gone) = %+v", r)
	}
	if r := res.Items[1]; r.Outcome != Deleted || r.SequenceNumber != 2 {
		t.Errorf("item 1 = %+v", r)
	}
	if r := res.Items[2]; r.Outcome != NotFound || r.NotFound != NotFoundScan || !strings.Contains(r.Detail, "delivered nothing more") {
		t.Errorf("item 2 (scan miss) = %+v", r)
	}
	if r := res.Items[3]; r.Outcome != Deleted || r.SequenceNumber != 6 {
		t.Errorf("item 3 = %+v", r)
	}
	if !slices.Equal(rcv.completed, []int64{2, 6}) {
		t.Errorf("completed = %v, want [2 6]", rcv.completed)
	}
}

func TestDeleteAllGoneLocksNothing(t *testing.T) {
	drv := &mockDriver{dlq: map[int64]Message{}}
	svc := NewService(drv, func() time.Time { return scanT0 }, nil)

	res, err := svc.DeleteBatch(context.Background(), delReq(
		DeleteItem{SequenceNumber: 91, Index: 0},
		DeleteItem{SequenceNumber: 92, Index: 1},
	))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if drv.rcvCalls != 0 || res.Locked != 0 || len(res.Log) != 0 {
		t.Fatalf("rcvCalls=%d locked=%d log=%v", drv.rcvCalls, res.Locked, res.Log)
	}
	for i, seq := range []int64{91, 92} {
		if r := res.Items[i]; r.SequenceNumber != seq || r.Outcome != NotFound || r.NotFound != NotFoundGone {
			t.Errorf("item %d = %+v", i, r)
		}
	}
}

func TestDeleteLockLostBeforeCompleteStopsAndAbandonsLeftovers(t *testing.T) {
	now := scanT0
	m2 := &scanMsg{seq: 2, until: scanT0.Add(time.Minute)}
	// Seq 4 expires within LockMargin once seq 2 completes and advances clock.
	m4 := &scanMsg{seq: 4, until: scanT0.Add(LockMargin + 5*time.Second)}
	m6 := &scanMsg{seq: 6, until: scanT0.Add(time.Minute)}

	rcv := &deleteRcv{
		script: []func(context.Context, int) ([]Locked, error){deliver(m2, m4, m6)},
		completeFn: func(_ context.Context, m Locked) error {
			if m.SequenceNumber() == 2 {
				now = now.Add(6 * time.Second) // m4 is now inside LockMargin
			}
			return nil
		},
	}
	drv := &mockDriver{dlq: dlqMap(1, 10), rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	res, err := svc.DeleteBatch(context.Background(), delReq(
		DeleteItem{SequenceNumber: 2, Index: 0},
		DeleteItem{SequenceNumber: 4, Index: 1},
		DeleteItem{SequenceNumber: 6, Index: 2},
	))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if res.Stopped != 4 {
		t.Fatalf("Stopped = %d, want 4", res.Stopped)
	}
	if res.Items[0].Outcome != Deleted {
		t.Errorf("item 0 = %+v", res.Items[0])
	}
	if r := res.Items[1]; r.Outcome != LockLost || !strings.Contains(r.Detail, "expires too soon") {
		t.Errorf("item 1 = %+v", r)
	}
	if r := res.Items[2]; r.Skipped != "not attempted: the batch stopped after the LockLost of seq 4" || r.MessageID != "id-6" {
		t.Errorf("item 2 = %+v", r)
	}
	if !slices.Equal(rcv.completed, []int64{2}) {
		t.Errorf("completed = %v, want [2]", rcv.completed)
	}
	if !slices.Contains(rcv.abandoned, 4) || !slices.Contains(rcv.abandoned, 6) {
		t.Errorf("abandoned = %v, want both 4 and 6", rcv.abandoned)
	}
}

func TestDeleteContextCanceledBeforeCompleteStopsAndAbandonsLeftovers(t *testing.T) {
	now := scanT0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rcv := &deleteRcv{
		script: []func(context.Context, int) ([]Locked, error){deliver(msgs(2, 5)...)},
		completeFn: func(_ context.Context, m Locked) error {
			if m.SequenceNumber() == 2 {
				cancel()
			}
			return nil
		},
	}
	drv := &mockDriver{dlq: dlqMap(2, 5), rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	res, err := svc.DeleteBatch(ctx, delReq(
		DeleteItem{SequenceNumber: 2, Index: 0},
		DeleteItem{SequenceNumber: 3, Index: 1},
		DeleteItem{SequenceNumber: 4, Index: 2},
	))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if res.Stopped != 3 {
		t.Fatalf("Stopped = %d, want 3", res.Stopped)
	}
	if res.Items[0].Outcome != Deleted {
		t.Errorf("item 0 = %+v", res.Items[0])
	}
	if r := res.Items[1]; r.Outcome != LockLost || !strings.Contains(r.Detail, "ran out of time") {
		t.Errorf("item 1 = %+v", r)
	}
	if r := res.Items[2]; !strings.Contains(r.Skipped, "LockLost of seq 3") {
		t.Errorf("item 2 = %+v", r)
	}
	if !slices.Equal(rcv.completed, []int64{2}) {
		t.Errorf("completed = %v, want [2]", rcv.completed)
	}
	if !slices.Contains(rcv.abandoned, 3) || !slices.Contains(rcv.abandoned, 4) {
		t.Errorf("abandoned = %v, want 3 and 4", rcv.abandoned)
	}
}

func TestDeleteBrokerLockLostDuringCompleteStopsAndAbandonsLeftovers(t *testing.T) {
	now := scanT0
	lockErr := &Error{Kind: ErrLockLost, Msg: "lock lost: the lock expired or was released"}
	rcv := &deleteRcv{
		script: []func(context.Context, int) ([]Locked, error){deliver(msgs(2, 6)...)},
		completeFn: func(_ context.Context, m Locked) error {
			if m.SequenceNumber() == 4 {
				return lockErr
			}
			return nil
		},
	}
	drv := &mockDriver{dlq: dlqMap(2, 6), rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	res, err := svc.DeleteBatch(context.Background(), delReq(
		DeleteItem{SequenceNumber: 2, Index: 0},
		DeleteItem{SequenceNumber: 4, Index: 2},
		DeleteItem{SequenceNumber: 5, Index: 3},
		DeleteItem{SequenceNumber: 6, Index: 4},
	))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if res.Stopped != 4 {
		t.Fatalf("Stopped = %d, want 4", res.Stopped)
	}
	if res.Items[0].Outcome != Deleted {
		t.Errorf("item 0 = %+v", res.Items[0])
	}
	if r := res.Items[1]; r.Outcome != LockLost || !errors.Is(r.Err, lockErr) || !strings.Contains(r.Detail, "lock lost") {
		t.Errorf("item 1 = %+v", r)
	}
	for _, i := range []int{2, 3} {
		if r := res.Items[i]; r.Skipped != "not attempted: the batch stopped after the LockLost of seq 4" {
			t.Errorf("item %d = %+v", i, r)
		}
	}
	if !slices.Equal(rcv.completed, []int64{2}) {
		t.Errorf("completed = %v, want [2]", rcv.completed)
	}
	for _, seq := range []int64{3, 4, 5, 6} {
		if !slices.Contains(rcv.abandoned, seq) {
			t.Errorf("seq %d not abandoned: %v", seq, rcv.abandoned)
		}
	}
}

func TestDeleteCompleteFailedStopsAndAbandonsLeftovers(t *testing.T) {
	now := scanT0
	boom := &Error{Kind: ErrConnection, Msg: "link detached"}
	abandonBoom := errors.New("abandon failed")
	dlq := dlqMap(1, 6)
	dlq[90] = Message{SequenceNumber: 90, MessageID: "id-90"} // precheck sees it, scan misses it

	rcv := &deleteRcv{
		script: []func(context.Context, int) ([]Locked, error){deliver(msgs(1, 6)...)},
		completeFn: func(_ context.Context, m Locked) error {
			if m.SequenceNumber() == 4 {
				return boom
			}
			return nil
		},
		abandonErrs: map[int64]error{6: abandonBoom},
	}
	drv := &mockDriver{dlq: dlq, rcv: rcv}
	svc := NewService(drv, func() time.Time { return now }, nil)

	res, err := svc.DeleteBatch(context.Background(), delReq(
		DeleteItem{SequenceNumber: 2, Index: 1},
		DeleteItem{SequenceNumber: 4, Index: 3},
		DeleteItem{SequenceNumber: 90, Index: 0}, // scan miss after stop
		DeleteItem{SequenceNumber: 5, Index: 4},
		DeleteItem{SequenceNumber: 6, Index: 5},
	))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if res.Stopped != 4 {
		t.Fatalf("Stopped = %d, want 4", res.Stopped)
	}
	if res.Items[0].Outcome != Deleted {
		t.Errorf("item 0 = %+v", res.Items[0])
	}
	if r := res.Items[1]; r.Outcome != CompleteFailed || !errors.Is(r.Err, boom) || r.Detail != "link detached" {
		t.Errorf("item 1 = %+v", r)
	}
	if r := res.Items[2]; r.Outcome != NotFound || r.NotFound != NotFoundScan || r.Skipped != "" {
		t.Errorf("item 2 (scan miss) = %+v", r)
	}
	for _, i := range []int{3, 4} {
		if r := res.Items[i]; r.Skipped != "not attempted: the batch stopped after the CompleteFailed of seq 4" {
			t.Errorf("item %d = %+v", i, r)
		}
	}
	if !slices.Equal(rcv.completed, []int64{2}) {
		t.Errorf("completed = %v, want [2]", rcv.completed)
	}
	if !slices.Contains(rcv.abandoned, 4) || !slices.Contains(rcv.abandoned, 5) {
		t.Errorf("abandoned = %v, want 4 and 5", rcv.abandoned)
	}
	if len(res.AbandonErrors) != 1 || res.AbandonErrors[0].SequenceNumber != 6 || !errors.Is(res.AbandonErrors[0].Err, abandonBoom) {
		t.Errorf("AbandonErrors = %+v", res.AbandonErrors)
	}
}

func TestDeleteRefusalsAndMaxBoundary(t *testing.T) {
	drv := &mockDriver{dlq: dlqMap(1, MaxDeleteBatch+5)}
	svc := NewService(drv, func() time.Time { return scanT0 }, nil)

	var overCap []DeleteItem
	for i := range MaxDeleteBatch + 1 {
		overCap = append(overCap, DeleteItem{SequenceNumber: int64(i + 1), Index: i})
	}
	cases := map[string]DeleteRequest{
		"active":    {Namespace: delNS, Entity: delQueue, SubQueue: Active, Items: []DeleteItem{{SequenceNumber: 1, Index: 0}}},
		"empty":     delReq(),
		"over cap":  delReq(overCap...),
		"duplicate": delReq(DeleteItem{SequenceNumber: 2, Index: 0}, DeleteItem{SequenceNumber: 2, Index: 1}),
	}
	for name, r := range cases {
		if _, err := svc.PlanDelete(context.Background(), r); KindOf(err) != ErrRefused {
			t.Errorf("PlanDelete %s: err = %v, want ErrRefused", name, err)
		}
		res, err := svc.DeleteBatch(context.Background(), r)
		if KindOf(err) != ErrRefused {
			t.Errorf("DeleteBatch %s: err = %v, want ErrRefused", name, err)
		}
		if len(res.Items) != len(r.Items) {
			t.Errorf("DeleteBatch %s: items len %d != %d", name, len(res.Items), len(r.Items))
		}
	}
	if len(drv.peekCalls) != 0 || drv.rcvCalls != 0 || drv.targetCalls != 0 || drv.sendCalls != 0 {
		t.Fatalf("refused calls touched driver: peek=%d rcv=%d target=%d send=%d", len(drv.peekCalls), drv.rcvCalls, drv.targetCalls, drv.sendCalls)
	}

	// Exact MaxDeleteBatch boundary is accepted.
	exact := overCap[:MaxDeleteBatch]
	plan, err := svc.PlanDelete(context.Background(), delReq(exact...))
	if err != nil {
		t.Fatalf("PlanDelete at MaxDeleteBatch (%d): %v", MaxDeleteBatch, err)
	}
	if len(plan.Items) != MaxDeleteBatch || plan.ScanLimit != ScanLimit(MaxDeleteBatch-1) {
		t.Fatalf("plan items=%d scanLimit=%d", len(plan.Items), plan.ScanLimit)
	}
}

func TestDeleteBrokerErrors(t *testing.T) {
	boom := &Error{Kind: ErrConnection, Msg: "dial tcp: refused"}

	t.Run("plan peek error", func(t *testing.T) {
		drv := &mockDriver{peekErr: boom}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		if _, err := svc.PlanDelete(context.Background(), delReq(DeleteItem{SequenceNumber: 1, Index: 0})); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})

	t.Run("delete precheck error", func(t *testing.T) {
		drv := &mockDriver{peekErr: boom}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		res, err := svc.DeleteBatch(context.Background(), delReq(DeleteItem{SequenceNumber: 1, Index: 0}))
		if !errors.Is(err, boom) || drv.rcvCalls != 0 || res.Locked != 0 {
			t.Fatalf("err=%v rcvCalls=%d locked=%d", err, drv.rcvCalls, res.Locked)
		}
	})

	t.Run("receiver open error", func(t *testing.T) {
		drv := &mockDriver{dlq: dlqMap(1, 3), rcvErr: boom}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		if _, err := svc.DeleteBatch(context.Background(), delReq(DeleteItem{SequenceNumber: 1, Index: 0})); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})

	t.Run("scan receive error abandons locked matches", func(t *testing.T) {
		rcv := &deleteRcv{
			script: []func(context.Context, int) ([]Locked, error){
				deliver(msgs(1, 3)...),
				func(context.Context, int) ([]Locked, error) { return nil, boom },
			},
		}
		drv := &mockDriver{dlq: dlqMap(1, 10), rcv: rcv}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		res, err := svc.DeleteBatch(context.Background(), delReq(
			DeleteItem{SequenceNumber: 2, Index: 1},
			DeleteItem{SequenceNumber: 9, Index: 8},
		))
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		if len(rcv.completed) != 0 || !rcv.closed || res.Locked != 3 {
			t.Fatalf("completed=%v closed=%v locked=%d", rcv.completed, rcv.closed, res.Locked)
		}
		for _, seq := range []int64{1, 2, 3} {
			if !slices.Contains(rcv.abandoned, seq) {
				t.Errorf("seq %d not abandoned on scan error: %v", seq, rcv.abandoned)
			}
		}
	})
}

func TestPlanDeleteAndPlanDeleteGuard(t *testing.T) {
	drv := &mockDriver{dlq: dlqMap(1, 5)}
	svc := NewService(drv, func() time.Time { return scanT0 }, nil)

	// PlanDeleteGuard: zero broker calls, Items is nil.
	gp, err := svc.PlanDeleteGuard(context.Background(), delNS, delSub, DeadLetter, 42)
	if err != nil {
		t.Fatalf("PlanDeleteGuard err: %v", err)
	}
	if gp.Source != "events/billing/$DLQ" || gp.ScanLimit != ScanLimit(42) || gp.ScanCost != scanCost(ScanLimit(42)) || len(gp.Warnings) == 0 || gp.Items != nil {
		t.Fatalf("guard plan: %+v", gp)
	}
	if len(drv.peekCalls) != 0 || drv.targetCalls != 0 || drv.rcvCalls != 0 {
		t.Fatalf("PlanDeleteGuard touched driver: peek=%d target=%d rcv=%d", len(drv.peekCalls), drv.targetCalls, drv.rcvCalls)
	}

	// PlanDeleteGuard refuses Active subqueue.
	if _, err := svc.PlanDeleteGuard(context.Background(), delNS, delQueue, Active, 0); KindOf(err) != ErrRefused {
		t.Fatalf("PlanDeleteGuard Active: err = %v, want ErrRefused", err)
	}

	// PlanDelete pre-checks each item and sets ScanLimit from max Index.
	plan, err := svc.PlanDelete(context.Background(), delReq(
		DeleteItem{SequenceNumber: 2, Index: 10},
		DeleteItem{SequenceNumber: 99, Index: 3},
		DeleteItem{SequenceNumber: 5, Index: 4},
	))
	if err != nil {
		t.Fatalf("PlanDelete err: %v", err)
	}
	if plan.Source != "orders/$DLQ" || plan.ScanLimit != ScanLimit(10) || len(plan.Warnings) == 0 {
		t.Fatalf("plan header: %+v", plan)
	}
	if len(plan.Items) != 3 || !plan.Items[0].Found || plan.Items[1].Found || !plan.Items[2].Found || plan.Items[2].Message.MessageID != "id-5" {
		t.Fatalf("plan items: %+v", plan.Items)
	}
	if len(drv.peekCalls) != 3 || drv.targetCalls != 0 || drv.rcvCalls != 0 {
		t.Fatalf("PlanDelete driver calls: peek=%d target=%d rcv=%d", len(drv.peekCalls), drv.targetCalls, drv.rcvCalls)
	}
}

func TestPlanBatchGuard(t *testing.T) {
	t.Run("queue with dedup makes zero peeks", func(t *testing.T) {
		drv := &mockDriver{targetInfo: TargetInfo{Exists: true, DuplicateDetection: true}}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		p, err := svc.PlanBatchGuard(context.Background(), delNS, delQueue, DeadLetter, 250)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if p.Source != "orders/$DLQ" || p.Target.Name != "orders" || p.Target.Kind != TargetQueue ||
			!p.DuplicateDetection || !p.NewIDByDefault || p.TargetUnknown ||
			p.ScanLimit != ScanLimit(250) || p.ScanCost != scanCost(ScanLimit(250)) ||
			p.SequenceNumber != 0 || p.Found || p.NewMessageID != "" ||
			len(p.MarkersRemoved) != 2 || len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "duplicate detection") {
			t.Fatalf("plan = %+v", p)
		}
		if drv.targetCalls != 1 || len(drv.peekCalls) != 0 || drv.rcvCalls != 0 {
			t.Fatalf("calls: target=%d peek=%d rcv=%d", drv.targetCalls, len(drv.peekCalls), drv.rcvCalls)
		}
	})

	t.Run("topic fan-out and no-manage fallback", func(t *testing.T) {
		drv := &mockDriver{targetInfo: TargetInfo{Exists: true, Subscriptions: 3}}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		p, err := svc.PlanBatchGuard(context.Background(), delNS, delSub, DeadLetter, 10)
		if err != nil {
			t.Fatalf("topic err: %v", err)
		}
		if p.Target.Name != "events" || p.Target.Kind != TargetTopic || p.Subscriptions != 3 || len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "3 subscriptions") {
			t.Fatalf("topic plan = %+v", p)
		}
		if len(drv.peekCalls) != 0 {
			t.Fatalf("peekCalls = %d, want 0", len(drv.peekCalls))
		}

		// No Manage rights: TargetInfo returns ErrUnauthorized -> assumed dedup + unknown subs.
		drv.targetErr = &Error{Kind: ErrUnauthorized, Msg: "HTTP 401"}
		p, err = svc.PlanBatchGuard(context.Background(), delNS, delSub, DeadLetter, 10)
		if err != nil {
			t.Fatalf("no-manage err: %v", err)
		}
		if !p.TargetUnknown || !p.DuplicateDetection || !p.NewIDByDefault || len(p.Warnings) != 2 {
			t.Fatalf("no-manage plan = %+v", p)
		}
		if len(drv.peekCalls) != 0 {
			t.Fatalf("peekCalls = %d, want 0", len(drv.peekCalls))
		}
	})

	t.Run("refusals and target error", func(t *testing.T) {
		drv := &mockDriver{targetInfo: TargetInfo{Exists: true}}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		if _, err := svc.PlanBatchGuard(context.Background(), delNS, delQueue, Active, 0); KindOf(err) != ErrRefused {
			t.Errorf("Active: err = %v", err)
		}

		drv.targetInfo = TargetInfo{Exists: false}
		if _, err := svc.PlanBatchGuard(context.Background(), delNS, delQueue, DeadLetter, 0); KindOf(err) != ErrRefused {
			t.Errorf("missing target: err = %v", err)
		}

		drv.targetInfo = TargetInfo{Exists: true, Subscriptions: 0}
		if _, err := svc.PlanBatchGuard(context.Background(), delNS, delSub, DeadLetter, 0); KindOf(err) != ErrRefused {
			t.Errorf("0 subs: err = %v", err)
		}

		boom := &Error{Kind: ErrConnection, Msg: "offline"}
		drv.targetErr = boom
		if _, err := svc.PlanBatchGuard(context.Background(), delNS, delQueue, DeadLetter, 0); !errors.Is(err, boom) {
			t.Errorf("conn err = %v", err)
		}
		if len(drv.peekCalls) != 0 {
			t.Errorf("peekCalls = %d, want 0", len(drv.peekCalls))
		}
	})

	t.Run("PlanBatch peeks exactly once per item without wasted seq-0 peek", func(t *testing.T) {
		drv := &mockDriver{
			dlq:        dlqMap(1, 5),
			targetInfo: TargetInfo{Exists: true},
		}
		svc := NewService(drv, func() time.Time { return scanT0 }, nil)
		bp, err := svc.PlanBatch(context.Background(), BatchRequest{
			Namespace: delNS, Entity: delQueue, SubQueue: DeadLetter,
			Items: []BatchItem{{SequenceNumber: 2, Index: 1}, {SequenceNumber: 4, Index: 3}},
		})
		if err != nil {
			t.Fatalf("PlanBatch err: %v", err)
		}
		if len(bp.Items) != 2 || !bp.Items[0].Found || !bp.Items[1].Found || bp.ScanLimit != ScanLimit(3) {
			t.Fatalf("bp = %+v", bp)
		}
		if drv.targetCalls != 1 || len(drv.peekCalls) != 2 {
			t.Fatalf("targetCalls=%d peekCalls=%d, want 1 and 2", drv.targetCalls, len(drv.peekCalls))
		}
	})
}
