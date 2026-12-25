package fake

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// Property tests for the DLQ operations of bus.Service: random queues,
// requests and broker faults, checked against docs/spec.md §6 and ADR 0002.

// foreignToken marks a message another consumer holds the lock of.
const foreignToken = -1

const healthyLock = time.Minute

// scenario is a drawn broker state, request and set of faults. It is plain
// data, so two operations can run on identical copies of it.
type scenario struct {
	entity  bus.Entity
	dlq     []bus.Message
	foreign map[int64]bool // locked by another consumer
	items   []scenarioItem
	mode    bus.MessageIDMode
	faults  scenarioFaults
}

type scenarioItem struct {
	seq     int64
	index   int
	edited  bool
	invalid bool // its edits touch a Dead-letter Marker
}

type scenarioFaults struct {
	noManage                bool
	receiveFailsAfter       int // receives that work before the link breaks; -1: never
	send, complete, abandon Fault
	slow                    map[Op]time.Duration // clock movement per call
	lock                    time.Duration
	cancelAt                Op // the caller gives up during this call
	cancels                 bool
}

func (f scenarioFaults) none() bool {
	return !f.noManage && f.receiveFailsAfter < 0 && f.send.Err == nil && f.complete.Err == nil &&
		f.abandon.Err == nil && len(f.slow) == 0 && f.lock == healthyLock && !f.cancels
}

// explain reports whether f can make this abandon fail.
func (f scenarioFaults) explain(ae bus.AbandonError) bool {
	switch {
	case errors.Is(ae.Err, errDetached):
		return f.receiveFailsAfter >= 0
	case errors.Is(ae.Err, errLockLost):
		tookEffect := f.complete.After && f.complete.Seq == ae.SequenceNumber
		return tookEffect || len(f.slow) > 0 || f.lock != healthyLock
	}
	return f.abandon.Err != nil && (f.abandon.Seq == 0 || f.abandon.Seq == ae.SequenceNumber)
}

func drawScenario(t *rapid.T, maxItems int) scenario {
	s := scenario{
		entity: rapid.SampledFrom([]bus.Entity{
			queue("orders"),             // plain queue
			queue("invoices"),           // duplicate detection
			sub("order-events/billing"), // topic with a filtered sibling
		}).Draw(t, "entity"),
		foreign: map[int64]bool{},
		mode:    rapid.SampledFrom([]bus.MessageIDMode{bus.MessageIDDefault, bus.MessageIDKeep, bus.MessageIDNew}).Draw(t, "mode"),
	}
	seq := int64(0)
	for i := range rapid.IntRange(0, 90).Draw(t, "dlq size") {
		seq += int64(rapid.SampledFrom([]int{1, 1, 1, 2, 5}).Draw(t, "seq gap"))
		m := deadLetterMessage(i, seq, "p", int(seq), Epoch)
		m.To, m.ReplyToSessionID, m.TimeToLive = "to", "reply-session", time.Duration(seq)*time.Hour
		if rapid.IntRange(0, 9).Draw(t, "unsupported") == 9 {
			m.Unsupported = "AMQP value body"
		}
		s.dlq = append(s.dlq, m)
		if rapid.IntRange(0, 19).Draw(t, "foreign lock") == 19 {
			s.foreign[seq] = true
		}
	}
	s.items = drawItems(t, s.dlq, maxItems)
	s.faults = drawFaults(t, s.items)
	return s
}

// drawItems picks distinct messages, some of them gone from the DLQ and
// some with a row index that no longer matches the queue.
func drawItems(t *rapid.T, dlq []bus.Message, maxItems int) []scenarioItem {
	last := int64(5)
	if len(dlq) > 0 {
		last += dlq[len(dlq)-1].SequenceNumber
	}
	seqs := rapid.SliceOfNDistinct(rapid.Int64Range(1, last), 1, min(maxItems, int(last)), rapid.ID[int64]).Draw(t, "requested seqs")
	stale := rapid.IntRange(0, 3).Draw(t, "stale rows") == 3
	var items []scenarioItem
	for _, seq := range seqs {
		it := scenarioItem{seq: seq, index: rowOf(dlq, seq)}
		if stale {
			it.index = rapid.IntRange(-1, 100).Draw(t, "stale index")
		}
		switch rapid.IntRange(0, 9).Draw(t, "edits") {
		case 7, 8:
			it.edited = true
		case 9:
			it.edited, it.invalid = true, true
		}
		items = append(items, it)
	}
	return items
}

func rowOf(dlq []bus.Message, seq int64) int {
	return max(0, slices.IndexFunc(dlq, func(m bus.Message) bool { return m.SequenceNumber == seq }))
}

func drawFaults(t *rapid.T, items []scenarioItem) scenarioFaults {
	f := scenarioFaults{receiveFailsAfter: -1, lock: healthyLock}
	if rapid.IntRange(0, 2).Draw(t, "faults") == 0 {
		return f
	}
	oneIn := func(n int, label string) bool { return rapid.IntRange(1, n).Draw(t, label) == n }
	target := func(label string) int64 { return rapid.SampledFrom(items).Draw(t, label).seq }
	brokerErr := func(label string) error {
		return rapid.SampledFrom([]error{errors.New("boom"), errLockLost, context.DeadlineExceeded}).Draw(t, label)
	}
	f.noManage = oneIn(5, "no manage rights")
	if oneIn(6, "receive breaks") {
		f.receiveFailsAfter = rapid.IntRange(0, 4).Draw(t, "receives before break")
	}
	if oneIn(2, "send fails") {
		f.send = Fault{Seq: target("send fault seq"), Err: brokerErr("send error")}
		switch rapid.IntRange(0, 2).Draw(t, "send failure") {
		case 0:
			f.send.Definite = true
		case 1:
			f.send.After = true
		}
	}
	if oneIn(2, "complete fails") {
		f.complete = Fault{Seq: target("complete fault seq"), Err: brokerErr("complete error"), After: rapid.Bool().Draw(t, "complete took effect")}
	}
	if oneIn(3, "abandon fails") {
		f.abandon = Fault{Seq: int64(rapid.IntRange(0, 90).Draw(t, "abandon fault seq")), Err: errors.New("abandon boom"), After: rapid.Bool().Draw(t, "abandon took effect")}
	}
	if oneIn(2, "slow broker") {
		f.slow = map[Op]time.Duration{}
		// Not abandons: they run at once, so a clock they move is not
		// reproducible.
		for _, op := range []Op{OpReceive, OpSend, OpComplete} {
			if d := rapid.IntRange(0, 30).Draw(t, "seconds per "+op.String()); d > 0 {
				f.slow[op] = time.Duration(d) * time.Second
			}
		}
	}
	if oneIn(5, "short locks") {
		// Around bus.LockMargin: expired on arrival, or after one slow call.
		f.lock = time.Duration(rapid.IntRange(5, 20).Draw(t, "lock seconds")) * time.Second
	}
	if oneIn(5, "caller cancels") {
		f.cancels = true
		f.cancelAt = rapid.SampledFrom([]Op{OpReceive, OpAbandon, OpSend, OpComplete}).Draw(t, "cancel at")
	}
	return f
}

type world struct {
	scenario
	b   *Backend
	clk *clock
	ctx context.Context

	mu   sync.Mutex
	late []string // calls made after their lock, context or receiver ran out
	open int      // receivers not closed yet
}

func (s scenario) build() *world {
	w := &world{scenario: s, clk: &clock{t: Epoch.Add(24 * time.Hour)}}
	w.b = New(WithClock(w.clk.now))
	now := w.clk.now()
	e := w.b.entity(prodNS.Name, s.entity.Path, s.entity.Kind)
	e.deadLetter, e.active, e.nextSeq = nil, nil, 1000
	for _, m := range s.dlq {
		st := &stored{msg: m}
		if s.foreign[m.SequenceNumber] {
			st.token, st.lockedUntil = foreignToken, now.Add(24*time.Hour)
		}
		e.deadLetter = append(e.deadLetter, st)
		if e.dedup != nil {
			e.dedup.seen[m.MessageID] = now // the first delivery is inside the window
		}
	}
	w.installFaults()
	return w
}

func (w *world) installFaults() {
	f := w.faults
	ctx, cancel := context.WithCancel(context.Background())
	w.ctx = ctx
	w.b.SetLockDuration(f.lock)
	w.b.svc = bus.NewService(&probe{driver: driver{w.b}, w: w, cancel: cancel}, w.b.clock, w.b.nextID)
	if f.noManage {
		w.b.SetFault(OpTargetInfo, Fault{Err: &bus.Error{Kind: bus.ErrUnauthorized, Msg: "Manage claim required"}})
	}
	w.b.SetFault(OpSend, f.send)
	w.b.SetFault(OpComplete, f.complete)
	w.b.SetFault(OpAbandon, f.abandon)
}

// probe is the fake driver, slowed down, broken and watched as the
// scenario says.
type probe struct {
	driver
	w        *world
	cancel   context.CancelFunc
	receives int
}

// call runs at the start of every broker call.
func (p *probe) call(op Op) {
	p.w.clk.add(p.w.faults.slow[op])
	if p.w.faults.cancels && p.w.faults.cancelAt == op {
		p.cancel()
	}
}

func (p *probe) Send(ctx context.Context, ns bus.Namespace, t bus.Target, m bus.Locked, id string, edits bus.Edits) (bool, error) {
	p.w.checkMargin(OpSend, m)
	p.w.checkContext(ctx, OpSend, m)
	p.call(OpSend)
	return p.driver.Send(ctx, ns, t, m, id, edits)
}

func (p *probe) DeadLetterReceiver(ctx context.Context, ns bus.Namespace, e bus.Entity) (bus.DeadLetterReceiver, error) {
	r, err := p.driver.DeadLetterReceiver(ctx, ns, e)
	if err != nil {
		return nil, err
	}
	p.w.open++
	return &probeReceiver{DeadLetterReceiver: r, p: p}, nil
}

type probeReceiver struct {
	bus.DeadLetterReceiver
	p     *probe
	first bus.Locked
}

func (r *probeReceiver) Close(ctx context.Context) error {
	r.p.w.open--
	return r.DeadLetterReceiver.Close(ctx)
}

func (r *probeReceiver) Receive(ctx context.Context, max int) ([]bus.Locked, error) {
	if r.p.receives++; r.p.receives-1 == r.p.w.faults.receiveFailsAfter {
		r.p.w.b.SetFault(OpReceive, Fault{Err: errors.New("link detached")})
	}
	if r.first != nil {
		r.p.w.checkMargin(OpReceive, r.first) // the scan stops before the first lock runs out
	}
	r.p.call(OpReceive)
	got, err := r.DeadLetterReceiver.Receive(ctx, max)
	if r.first == nil && len(got) > 0 {
		r.first = got[0]
	}
	return got, err
}

func (r *probeReceiver) Abandon(ctx context.Context, m bus.Locked) error {
	r.p.call(OpAbandon)
	r.p.w.checkContext(ctx, OpAbandon, m)
	return r.DeadLetterReceiver.Abandon(ctx, m)
}

func (r *probeReceiver) Complete(ctx context.Context, m bus.Locked) error {
	if !slices.Contains(r.p.w.did(OpSend), m.SequenceNumber()) {
		r.p.w.checkMargin(OpComplete, m) // after a send the original is completed whatever is left
	}
	r.p.call(OpComplete)
	r.p.w.checkContext(ctx, OpComplete, m)
	return r.DeadLetterReceiver.Complete(ctx, m)
}

// checkMargin notes a call that relies on a lock within bus.LockMargin of
// expiring (spec §6 steps 3.1 and 3.3).
func (w *world) checkMargin(op Op, m bus.Locked) {
	if left := m.LockedUntil().Sub(w.clk.now()); left <= bus.LockMargin {
		w.noteLate("%s with %s left on the lock of seq %d", op, left, m.SequenceNumber())
	}
}

// checkContext notes a send, or a settle that releases a lock, on a context
// the caller already ended.
func (w *world) checkContext(ctx context.Context, op Op, m bus.Locked) {
	if ctx.Err() != nil {
		w.noteLate("%s of seq %d on a dead context", op, m.SequenceNumber())
	}
}

func (w *world) noteLate(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.late = append(w.late, fmt.Sprintf(format, args...))
}

// heal ends every fault and outlasts every lock, foreign ones included.
func (w *world) heal() {
	for _, op := range []Op{OpTargetInfo, OpReceive, OpSend, OpComplete, OpAbandon} {
		w.b.SetFault(op, Fault{})
	}
	w.b.SetLockDuration(healthyLock)
	w.clk.add(48 * time.Hour)
	w.faults = scenarioFaults{receiveFailsAfter: -1, lock: healthyLock}
	w.ctx = context.Background()
	w.b.ResetEvents()
}

func editsFor(it scenarioItem) bus.Edits {
	var e bus.Edits
	if it.edited {
		subject := fmt.Sprint("subject ", it.seq)
		e = bus.Edits{
			Properties: []bus.PropertyEdit{{Key: "fix", Type: bus.TypeLong, Value: it.seq}},
			Subject:    &subject, ContentType: new(string),
			Body: fmt.Append(nil, "body ", it.seq), BodyEdited: true,
		}
	}
	if it.invalid {
		e.Properties = append(e.Properties, bus.PropertyEdit{Key: bus.MarkerDeadLetterReason, Remove: true})
	}
	return e
}

func (w *world) batchRequest(items []scenarioItem) bus.BatchRequest {
	r := bus.BatchRequest{Namespace: prodNS, Entity: w.entity, SubQueue: bus.DeadLetter, MessageID: w.mode}
	for _, it := range items {
		r.Items = append(r.Items, bus.BatchItem{SequenceNumber: it.seq, Index: it.index, Edits: editsFor(it)})
	}
	return r
}

func (w *world) deleteRequest(items []scenarioItem) bus.DeleteRequest {
	r := bus.DeleteRequest{Namespace: prodNS, Entity: w.entity, SubQueue: bus.DeadLetter}
	for _, it := range items {
		r.Items = append(r.Items, bus.DeleteItem{SequenceNumber: it.seq, Index: it.index})
	}
	return r
}

func (w *world) singleRequest() bus.RepairRequest {
	it := w.items[0]
	return bus.RepairRequest{
		Namespace: prodNS, Entity: w.entity, SubQueue: bus.DeadLetter,
		SequenceNumber: it.seq, Index: it.index, MessageID: w.mode, Edits: editsFor(it),
	}
}

// dedup reports whether the target has duplicate detection.
func (s scenario) dedup() bool { return s.entity.Path == "invoices" }

func (w *world) left() []bus.Message { return dlq(w.b, w.entity) }

func (w *world) inDLQ(seq int64) bool { _, ok := find(w.left(), seq); return ok }

// did are the calls of op that took effect, in order.
func (w *world) did(op Op) []int64 {
	var out []int64
	for _, e := range w.b.Events() {
		if e.Op == op {
			out = append(out, e.Seq)
		}
	}
	return out
}

// result is what a bulk repair and a bulk delete report in common.
type result struct {
	stopped       int64
	locked        int
	abandonErrors []bus.AbandonError
	log           []bus.LogLine
}

// checkCall is what holds after every call, whatever went wrong in it.
func checkCall(t *rapid.T, w *world, res result, maxIndex int) {
	// ADR 0002: no lock outlives the call, unless its abandon failed and
	// that is reported.
	reported := map[int64]bool{}
	for _, ae := range res.abandonErrors {
		reported[ae.SequenceNumber] = true
		if !w.faults.explain(ae) {
			t.Fatalf("abandon of seq %d failed without a fault: %v\n%v", ae.SequenceNumber, ae.Err, res.log)
		}
	}
	for _, s := range w.b.entity(prodNS.Name, w.entity.Path, w.entity.Kind).deadLetter {
		if s.token != 0 && s.token != foreignToken && w.clk.now().Before(s.lockedUntil) && !reported[s.msg.SequenceNumber] {
			t.Fatalf("seq %d is still locked and no failed abandon is reported\n%v", s.msg.SequenceNumber, res.log)
		}
	}
	if limit := bus.ScanLimit(maxIndex); res.locked > limit {
		t.Fatalf("locked %d messages, scan limit %d", res.locked, limit)
	}
	if got := len(w.did(OpReceive)); got != res.locked {
		t.Fatalf("Locked = %d, the broker locked %d", res.locked, got)
	}
	checkLog(t, w, res.log)
	if len(w.late) > 0 || w.open != 0 {
		t.Fatalf("%d receivers left open, late calls %q\n%v", w.open, w.late, res.log)
	}
	// Only requested messages leave the DLQ.
	for _, m := range w.dlq {
		requested := slices.ContainsFunc(w.items, func(it scenarioItem) bool { return it.seq == m.SequenceNumber })
		if !requested && !w.inDLQ(m.SequenceNumber) {
			t.Fatalf("seq %d left the DLQ without being requested", m.SequenceNumber)
		}
	}
}

// checkLog: every send and complete that took effect has its line, in
// order, and a line without an effect is an error line.
func checkLog(t *rapid.T, w *world, log []bus.LogLine) {
	var effects []string
	for _, e := range w.b.Events() {
		if e.Op == OpSend || e.Op == OpComplete {
			effects = append(effects, fmt.Sprintf("%s %s/$DLQ seq %d ", e.Op, w.entity.Path, e.Seq))
		}
	}
	for _, l := range log {
		if !strings.HasPrefix(l.Text, "send ") && !strings.HasPrefix(l.Text, "complete ") {
			continue
		}
		if len(effects) > 0 && strings.HasPrefix(l.Text, effects[0]) {
			effects = effects[1:]
		} else if !l.Err {
			t.Fatalf("log line %q claims a call the broker did not see next (%v)", l.Text, effects)
		}
	}
	if len(effects) > 0 {
		t.Fatalf("calls missing from the log: %v\n%v", effects, log)
	}
}

// checkRequestOrder: sends or completes follow the order of the request.
func checkRequestOrder(t *rapid.T, w *world, op Op) {
	pos := map[int64]int{}
	for i, it := range w.items {
		pos[it.seq] = i
	}
	if got := w.did(op); !slices.IsSortedFunc(got, func(a, b int64) int { return cmp.Compare(pos[a], pos[b]) }) {
		t.Fatalf("%s order %v does not follow the request %v", op, got, w.items)
	}
}

// checkStop: the first item with a stopping outcome is the last one
// attempted; every later one is skipped or was not found.
func checkStop(t *rapid.T, w *world, stopped int64, stops, attempted func(i int) bool) {
	var first int64
	for i, it := range w.items {
		if first != 0 && attempted(i) {
			t.Fatalf("seq %d attempted after the batch stopped at seq %d", it.seq, first)
		}
		if first == 0 && stops(i) {
			first = it.seq
		}
	}
	if stopped != first {
		t.Fatalf("Stopped = %d, want %d", stopped, first)
	}
}

func isRefusal(skipped string) bool { return strings.HasPrefix(skipped, "refused: ") }

func TestPropertyRepairBatch(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		w := drawScenario(t, bus.MaxBatch).build()
		req := w.batchRequest(w.items)
		plan, planErr := w.b.PlanBatch(w.ctx, req)
		if ev := w.b.Events(); planErr != nil || len(ev) != 0 {
			t.Fatalf("plan: err %v, broker calls %v", planErr, ev)
		}

		res, err := w.b.RepairBatch(w.ctx, req)

		checkCall(t, w, result{res.Stopped, res.Locked, res.AbandonErrors, res.Log}, maxRow(w.items))
		if err != nil {
			if len(w.did(OpSend)) != 0 || len(w.left()) != len(w.dlq) {
				t.Fatalf("error %v, but something was sent or completed: %v", err, w.b.Events())
			}
		} else {
			checkRequestOrder(t, w, OpSend)
			checkRequestOrder(t, w, OpComplete)
			for i := range res.Items {
				checkRepaired(t, w, w.items[i], plan.Items[i], res.Items[i])
			}
			checkStop(t, w, res.Stopped, func(i int) bool {
				o := res.Items[i].Outcome
				return res.Items[i].Skipped == "" && (o == bus.SendUncertain || o == bus.CleanupPending)
			}, func(i int) bool {
				return res.Items[i].Skipped == "" && res.Items[i].Outcome != bus.NotFound
			})
		}
		checkRepairRetry(t, w, res, err)
	})
}

func maxRow(items []scenarioItem) int {
	m := 0
	for _, it := range items {
		m = max(m, it.index)
	}
	return m
}

func checkRepaired(t *rapid.T, w *world, it scenarioItem, plan bus.BatchPlanItem, r bus.BatchItemResult) {
	orig, existed := find(w.dlq, it.seq)
	sent, left := slices.Contains(w.did(OpSend), it.seq), w.inDLQ(it.seq)
	fail := func(why string) {
		t.Helper()
		t.Fatalf("seq %d: %s (outcome %v, skipped %q, detail %q, sent %v, left in DLQ %v)", it.seq, why, r.Outcome, r.Skipped, r.Detail, sent, left)
	}
	if plan.Found != existed || (plan.Refused != "") != isRefusal(r.Skipped) {
		fail(fmt.Sprintf("the plan (%+v) and the run disagree", plan))
	}
	if wantRefused := existed && (it.invalid || orig.Unsupported != ""); wantRefused != isRefusal(r.Skipped) {
		fail(fmt.Sprintf("refused, want %v", wantRefused))
	}
	switch {
	case r.Skipped != "":
		if sent || !left {
			fail("skipped, but it was touched")
		}
		return
	case w.faults.none() && r.Outcome != bus.Resubmitted && existed && !w.foreign[it.seq] && !hasStaleRow(w):
		fail("not resubmitted on a healthy broker")
	}
	switch r.Outcome {
	case bus.Resubmitted:
		if !existed || !sent || left {
			fail("not one copy sent and the original gone")
		}
		checkCopy(t, w, it, orig, r)
	case bus.CleanupPending:
		if !sent {
			fail("the copy was not sent")
		}
		checkCopy(t, w, it, orig, r)
	case bus.SendUncertain:
		if !left || w.faults.send.Definite {
			fail("the original is gone, or the send was definitely rejected")
		}
	case bus.SendFailed, bus.LockLost:
		if sent || !left {
			fail("nothing may be sent and the original stays")
		}
	case bus.NotFound:
		if sent || left != existed || existed != (r.NotFound == bus.NotFoundScan) {
			fail("wrong NotFound cause, or the message was touched")
		}
	default:
		fail("not an outcome of a repair")
	}
}

func hasStaleRow(w *world) bool {
	return slices.ContainsFunc(w.items, func(it scenarioItem) bool { return it.index != rowOf(w.dlq, it.seq) })
}

// checkCopy: the copy is delivered once, carries its own edits and no
// marker, and has the MessageId the request asked for.
func checkCopy(t *rapid.T, w *world, it scenarioItem, orig bus.Message, r bus.BatchItemResult) {
	assumedDedup := w.dedup() || w.faults.noManage
	newID := w.mode == bus.MessageIDNew || w.mode == bus.MessageIDDefault && assumedDedup
	if r.OldMessageID != orig.MessageID || (r.NewMessageID != orig.MessageID) != newID {
		t.Fatalf("seq %d: MessageId %q → %q, want a new one: %v", it.seq, r.OldMessageID, r.NewMessageID, newID)
	}
	var copies []bus.Message
	for _, m := range active(w.b, w.entity) {
		if m.CorrelationID == orig.CorrelationID {
			copies = append(copies, m)
		}
	}
	if w.dedup() && !newID {
		return // the broker drops a kept id it has seen (spec §6.1)
	}
	if len(copies) != 1 {
		t.Fatalf("seq %d: %d copies delivered, want 1", it.seq, len(copies))
	}
	want := orig
	want.Properties = slices.Clone(orig.Properties)
	if it.edited {
		want.Properties = append(want.Properties, bus.Property{Key: "fix", Type: bus.TypeLong, Value: it.seq})
		want.Body, want.Subject, want.ContentType = fmt.Append(nil, "body ", it.seq), fmt.Sprint("subject ", it.seq), ""
	}
	want.MessageID = r.NewMessageID
	// Set by the broker, never copied.
	want.SequenceNumber, want.EnqueuedTime, want.DeliveryCount = copies[0].SequenceNumber, copies[0].EnqueuedTime, 0
	want.DeadLetterReason, want.DeadLetterErrorDescription = "", ""
	if !reflect.DeepEqual(copies[0], want) {
		t.Fatalf("seq %d: copy\n%+v, want\n%+v", it.seq, copies[0], want)
	}
}

// checkRepairRetry: once the broker is healthy again, a retry with fresh
// rows finishes every item the first call left retryable (spec §6 step 4).
func checkRepairRetry(t *rapid.T, w *world, first bus.BatchResult, err error) {
	var retry []scenarioItem
	for i, it := range w.items {
		r := first.Items[i]
		m, ok := find(w.left(), it.seq)
		pending := err == nil && r.Skipped == "" && (r.Outcome == bus.SendUncertain || r.Outcome == bus.CleanupPending)
		if !ok || pending || it.invalid || m.Unsupported != "" {
			continue
		}
		it.index = rowOf(w.left(), it.seq)
		retry = append(retry, it)
	}
	if len(retry) == 0 {
		return
	}
	w.heal()
	res, err := w.b.RepairBatch(w.ctx, w.batchRequest(retry))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	for i, r := range res.Items {
		if r.Skipped != "" || r.Outcome != bus.Resubmitted || w.inDLQ(retry[i].seq) {
			t.Fatalf("retry of seq %d: %v %q (%s)", retry[i].seq, r.Outcome, r.Skipped, r.Detail)
		}
	}
}

func TestPropertyDeleteBatch(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		w := drawScenario(t, bus.MaxDeleteBatch).build()
		req := w.deleteRequest(w.items)
		plan, planErr := w.b.PlanDelete(w.ctx, req)
		if ev := w.b.Events(); planErr != nil || len(ev) != 0 {
			t.Fatalf("plan: err %v, broker calls %v", planErr, ev)
		}

		res, err := w.b.DeleteBatch(w.ctx, req)

		checkCall(t, w, result{res.Stopped, res.Locked, res.AbandonErrors, res.Log}, maxRow(w.items))
		if sent := w.did(OpSend); len(sent) != 0 {
			t.Fatalf("a delete sent %v", sent)
		}
		if err != nil {
			if len(w.left()) != len(w.dlq) {
				t.Fatalf("error %v, but something was completed: %v", err, w.b.Events())
			}
		} else {
			checkRequestOrder(t, w, OpComplete)
			for i := range res.Items {
				checkDeleted(t, w, w.items[i], plan.Items[i], res.Items[i])
			}
			checkStop(t, w, res.Stopped, func(i int) bool {
				o := res.Items[i].Outcome
				return res.Items[i].Skipped == "" && (o == bus.LockLost || o == bus.CompleteFailed)
			}, func(i int) bool {
				return res.Items[i].Skipped == "" && res.Items[i].Outcome != bus.NotFound
			})
		}
		checkDeleteRetry(t, w)
	})
}

func checkDeleted(t *rapid.T, w *world, it scenarioItem, plan bus.DeletePlanItem, r bus.DeleteItemResult) {
	_, existed := find(w.dlq, it.seq)
	left := w.inDLQ(it.seq)
	fail := func(why string) {
		t.Helper()
		t.Fatalf("seq %d: %s (outcome %v, skipped %q, detail %q, left in DLQ %v)", it.seq, why, r.Outcome, r.Skipped, r.Detail, left)
	}
	if plan.Found != existed {
		fail("the plan is wrong about it")
	}
	if r.Skipped != "" {
		if !left {
			fail("skipped, but it is gone")
		}
		return
	}
	if w.faults.none() && existed && !w.foreign[it.seq] && !hasStaleRow(w) && r.Outcome != bus.Deleted {
		fail("not deleted on a healthy broker")
	}
	switch r.Outcome {
	case bus.Deleted:
		if !existed || left {
			fail("it is still there, or never was")
		}
	case bus.LockLost, bus.CompleteFailed:
		if r.Err != nil && (bus.KindOf(r.Err) == bus.ErrLockLost) != (r.Outcome == bus.LockLost) {
			fail(fmt.Sprintf("the outcome does not match the error %v", r.Err))
		}
		// The complete may have taken effect before its error came back.
		if !left && !(w.faults.complete.After && w.faults.complete.Seq == it.seq) {
			fail("it is gone")
		}
	case bus.NotFound:
		if left != existed || existed != (r.NotFound == bus.NotFoundScan) {
			fail("wrong NotFound cause, or the message was touched")
		}
	default:
		fail("not an outcome of a delete")
	}
}

// checkDeleteRetry: once the broker is healthy again, deleting the same
// messages with fresh rows leaves none of them.
func checkDeleteRetry(t *rapid.T, w *world) {
	retry := slices.Clone(w.items)
	for i := range retry {
		retry[i].index = rowOf(w.left(), retry[i].seq)
	}
	w.heal()
	res, err := w.b.DeleteBatch(w.ctx, w.deleteRequest(retry))
	if err != nil || res.Stopped != 0 {
		t.Fatalf("retry: err %v, stopped %d", err, res.Stopped)
	}
	for _, it := range retry {
		if w.inDLQ(it.seq) {
			t.Fatalf("seq %d survived the retry", it.seq)
		}
	}
}

// calls are the state-changing broker calls. Abandons run at once, so runs
// of them are sorted.
func (w *world) calls() []Event {
	ev := w.b.Events()
	for i := 0; i < len(ev); {
		j := i
		for j < len(ev) && ev[j].Op == OpAbandon {
			j++
		}
		slices.SortFunc(ev[i:j], func(a, b Event) int { return cmp.Compare(a.Seq, b.Seq) })
		i = max(j, i+1)
	}
	return ev
}

func failedAbandons(errs []bus.AbandonError) map[int64]error {
	out := map[int64]error{}
	for _, ae := range errs {
		out[ae.SequenceNumber] = ae.Err
	}
	return out
}

func sameEnd(t *rapid.T, a, b *world) {
	if x, y := a.calls(), b.calls(); !slices.Equal(x, y) {
		t.Fatalf("broker calls differ:\n%v\n%v", x, y)
	}
	if !reflect.DeepEqual(a.left(), b.left()) || !reflect.DeepEqual(active(a.b, a.entity), active(b.b, b.entity)) {
		t.Fatal("the queues differ")
	}
}

func TestPropertyRepairIsABatchOfOne(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := drawScenario(t, 1)
		s.items[0].invalid = false // Repair refuses these before its pre-check, a batch after
		one, batch := s.build(), s.build()

		r, err := one.b.Repair(one.ctx, one.singleRequest())
		br, berr := batch.b.RepairBatch(batch.ctx, batch.batchRequest(s.items))

		sameEnd(t, one, batch)
		checkCall(t, one, result{0, r.Locked, r.AbandonErrors, r.Log}, s.items[0].index)
		it := br.Items[0]
		if isRefusal(it.Skipped) {
			if bus.KindOf(err) != bus.ErrRefused || berr != nil {
				t.Fatalf("batch skipped it (%s), Repair: %v", it.Skipped, err)
			}
			return
		}
		if (err != nil) != (berr != nil) {
			t.Fatalf("errors differ: %v, %v", err, berr)
		}
		if r.Outcome != it.Outcome || r.NotFound != it.NotFound || r.Detail != it.Detail || r.NewMessageID != it.NewMessageID ||
			!slices.Equal(r.Log, br.Log) || !reflect.DeepEqual(failedAbandons(r.AbandonErrors), failedAbandons(br.AbandonErrors)) {
			t.Fatalf("results differ:\n%+v\n%+v\n%v", r, it.RepairResult, br.Log)
		}
	})
}

// A retry passes the previous attempt's id, so duplicate detection can
// drop a second copy (spec §6 step 4).
func TestPropertyRepairUsesTheGivenMessageID(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		w := drawScenario(t, 1).build()
		w.heal()
		w.items[0].index, w.items[0].invalid = rowOf(w.dlq, w.items[0].seq), false
		orig, found := find(w.dlq, w.items[0].seq)
		if !found || orig.Unsupported != "" {
			t.Skip("nothing to repair")
		}
		req := w.singleRequest()
		req.NewMessageID = "previous-attempt"

		r, err := w.b.Repair(w.ctx, req)

		newID := w.mode == bus.MessageIDNew || w.mode == bus.MessageIDDefault && w.dedup()
		want := orig.MessageID
		if newID {
			want = req.NewMessageID
		}
		if err != nil || r.Outcome != bus.Resubmitted || r.NewMessageID != want {
			t.Fatalf("%v (%v), MessageId %q, want %q", r.Outcome, err, r.NewMessageID, want)
		}
		copies := active(w.b, w.entity)
		if len(copies) != 1 || copies[0].MessageID != want {
			t.Fatalf("copies %+v, want one with MessageId %q", copies, want)
		}
	})
}

func TestPropertyFinishCleanupIsADeleteOfOne(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := drawScenario(t, 1)
		one, batch := s.build(), s.build()

		r, err := one.b.FinishCleanup(one.ctx, one.singleRequest())
		br, berr := batch.b.DeleteBatch(batch.ctx, batch.deleteRequest(s.items))

		sameEnd(t, one, batch)
		checkCall(t, one, result{0, r.Locked, r.AbandonErrors, r.Log}, s.items[0].index)
		if sent := one.did(OpSend); len(sent) != 0 {
			t.Fatalf("a cleanup sent %v", sent)
		}
		it := br.Items[0]
		if berr != nil || it.Err != nil {
			if err == nil {
				t.Fatalf("delete failed (%v, %v), cleanup did not", berr, it.Err)
			}
			return
		}
		want := it.Outcome
		if want == bus.Deleted {
			want = bus.Cleaned
		}
		if err != nil || r.Outcome != want || r.NotFound != it.NotFound || !slices.Equal(r.Log, br.Log) {
			t.Fatalf("cleanup %+v (%v), delete %+v", r, err, it)
		}
	})
}
