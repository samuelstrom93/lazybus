//go:build azure

// Opt-in real-namespace bulk sizing measurement against lazybus-e2e-q (Basic
// tier, LockDuration=PT30S). Skipped during normal `go test -tags azure ./...`
// unless LAZYBUS_MEASURE_BULK=1 is explicitly set:
//
//	LAZYBUS_AZURE_NAMESPACE=sb-lazybus-test-81abd072.servicebus.windows.net \
//	  LAZYBUS_MEASURE_BULK=1 \
//	  go test -tags azure -v -timeout 10m -run TestMeasureBulkSizing ./internal/bus/azure
package azure_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/messaging/azservicebus"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/azure"
)

const (
	measureBodyPadSize = 940 // ~1 KB JSON body with envelope fields
	measureCallTimeout = 2 * time.Minute
	measureSeedTimeout = 3 * time.Minute
)

func TestMeasureBulkSizing(t *testing.T) {
	if os.Getenv("LAZYBUS_MEASURE_BULK") != "1" {
		t.Skip("LAZYBUS_MEASURE_BULK != 1 (opt-in bulk sizing benchmark)")
	}
	e := setupAzure(t)
	q := queue(qMain)
	t.Cleanup(func() { e.drainAll(t, q) })

	svc, metrics := azure.NewMeasuredService(e.b)

	// Warm up the send link once so C=25 in Matrix 1 is not penalized by
	// first-time AMQP sender link establishment.
	t.Run("warmup", func(t *testing.T) {
		e.drainAll(t, q)
		t.Cleanup(func() { e.drainAll(t, q) })
		msgs := seedBulkDLQ(t, e, q, 1, "warm")
		metrics.Reset()
		ctx, cancel := context.WithTimeout(context.Background(), measureCallTimeout)
		defer cancel()
		start := time.Now()
		res, err := svc.RepairBatch(ctx, bus.BatchRequest{
			Namespace: e.ns, Entity: q.entity(), SubQueue: bus.DeadLetter,
			Items: []bus.BatchItem{{SequenceNumber: msgs[0].SequenceNumber, Index: 0}},
		})
		total := time.Since(start)
		if err != nil {
			t.Fatalf("warmup RepairBatch: %v", err)
		}
		t.Logf("warmup: total=%s guard=%s precheck=%s open=%s scan=%s send1=%s comp1=%s close=%s locked=%d",
			ms(total), ms(metrics.GuardWall), ms(metrics.PrecheckWall()), ms(metrics.OpenWall),
			ms(metrics.ScanWall()), ms(metrics.FirstSendDur), ms(metrics.FirstCompleteDur),
			ms(metrics.CloseWall), res.Locked)
	})

	// Matrix 1: Resubmit chunk size C in {25, 50, 75, 100} at head (N = 0).
	bestResubmitC := 25
	t.Run("matrix1_resubmit_head", func(t *testing.T) {
		for _, c := range []int{25, 50, 75, 100} {
			t.Run(fmt.Sprintf("C=%d", c), func(t *testing.T) {
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, c, fmt.Sprintf("m1-c%d", c))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxBatch: c})
				defer restore()

				items := makeBatchItems(msgs, 0, c)
				res, total, err := runMeasuredResubmit(t, svc, metrics, e.ns, q.entity(), items)
				if err != nil {
					t.Fatalf("RepairBatch C=%d: %v", c, err)
				}
				counts := countBatchOutcomes(res)
				logResubmitRow(t, fmt.Sprintf("M1 N=0 C=%d SB=%d", c, bus.ScanBatch), total, metrics, res, counts)

				lockPhase := metrics.ScanWall() + metrics.ScanAbandonWall() + metrics.SettleWall()
				if counts.resubmitted == c && counts.lockLost == 0 && len(res.AbandonErrors) == 0 && lockPhase <= 10*time.Second {
					bestResubmitC = c
				}
			})
		}
		t.Logf("matrix1 selected bestResubmitC=%d (target: scan+abandon+settle <= 10s, 0 LockLost)", bestResubmitC)
	})

	// Matrix 2: Delete chunk size C in {25, 50, 75, 100, 150} at head (N = 0).
	bestDeleteC := 25
	t.Run("matrix2_delete_head", func(t *testing.T) {
		for _, c := range []int{25, 50, 75, 100, 150} {
			t.Run(fmt.Sprintf("C=%d", c), func(t *testing.T) {
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, c, fmt.Sprintf("m2-c%d", c))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxDeleteBatch: c})
				defer restore()

				items := makeDeleteItems(msgs, 0, c)
				res, total, err := runMeasuredDelete(t, svc, metrics, e.ns, q.entity(), items)
				if err != nil {
					t.Fatalf("DeleteBatch C=%d: %v", c, err)
				}
				counts := countDeleteOutcomes(res)
				logDeleteRow(t, fmt.Sprintf("M2 N=0 C=%d SB=%d", c, bus.ScanBatch), total, metrics, res, counts)

				lockPhase := metrics.ScanWall() + metrics.ScanAbandonWall() + metrics.SettleWall()
				if counts.deleted == c && counts.lockLost == 0 && counts.completeFailed == 0 && len(res.AbandonErrors) == 0 && lockPhase <= 10*time.Second {
					bestDeleteC = c
				}
			})
		}
		t.Logf("matrix2 selected bestDeleteC=%d (target: scan+abandon+settle <= 10s, 0 LockLost)", bestDeleteC)
	})

	// Matrix 3a: Resubmit behind N unpicked siblings.
	t.Run("matrix3a_resubmit_depth", func(t *testing.T) {
		c := bestResubmitC
		for _, n := range []int{50, 100, 200, 400} {
			t.Run(fmt.Sprintf("N=%d_C=%d", n, c), func(t *testing.T) {
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, n+c, fmt.Sprintf("m3r-n%d", n))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxBatch: c})
				defer restore()

				items := makeBatchItems(msgs, n, c)
				res, total, err := runMeasuredResubmit(t, svc, metrics, e.ns, q.entity(), items)
				if err != nil {
					t.Fatalf("RepairBatch N=%d C=%d: %v", n, c, err)
				}
				counts := countBatchOutcomes(res)
				logResubmitRow(t, fmt.Sprintf("M3a N=%d C=%d SB=%d", n, c, bus.ScanBatch), total, metrics, res, counts)
			})
		}
	})

	// Matrix 3b: Delete behind N unpicked siblings.
	t.Run("matrix3b_delete_depth", func(t *testing.T) {
		c := bestDeleteC
		for _, n := range []int{50, 100, 200, 400} {
			t.Run(fmt.Sprintf("N=%d_C=%d", n, c), func(t *testing.T) {
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, n+c, fmt.Sprintf("m3d-n%d", n))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxDeleteBatch: c})
				defer restore()

				items := makeDeleteItems(msgs, n, c)
				res, total, err := runMeasuredDelete(t, svc, metrics, e.ns, q.entity(), items)
				if err != nil {
					t.Fatalf("DeleteBatch N=%d C=%d: %v", n, c, err)
				}
				counts := countDeleteOutcomes(res)
				logDeleteRow(t, fmt.Sprintf("M3b N=%d C=%d SB=%d", n, c, bus.ScanBatch), total, metrics, res, counts)
			})
		}
	})

	// Matrix 3c: Back-to-back 2-chunk runs behind N in {100, 200} to validate
	// releaseGrace=500ms at scale (chunk 2 immediately sees all N siblings +
	// next C targets with zero stranded locks).
	t.Run("matrix3c_two_chunks", func(t *testing.T) {
		for _, n := range []int{100, 200} {
			t.Run(fmt.Sprintf("resubmit_N=%d_C=%d", n, bestResubmitC), func(t *testing.T) {
				c := bestResubmitC
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, n+2*c, fmt.Sprintf("m3c-r-n%d", n))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxBatch: c})
				defer restore()

				chunk1 := makeBatchItems(msgs, n, c)
				res1, tot1, err := runMeasuredResubmit(t, svc, metrics, e.ns, q.entity(), chunk1)
				if err != nil {
					t.Fatalf("chunk1 RepairBatch N=%d C=%d: %v", n, c, err)
				}
				logResubmitRow(t, fmt.Sprintf("M3c-R1 N=%d C=%d", n, c), tot1, metrics, res1, countBatchOutcomes(res1))

				// Chunk 2 immediately targets the next C messages, which now
				// sit at indices [n .. n+c-1] after chunk 1 completed [n .. n+c-1].
				chunk2 := makeBatchItemsWithIndexOffset(msgs, n+c, c, n)
				res2, tot2, err := runMeasuredResubmit(t, svc, metrics, e.ns, q.entity(), chunk2)
				if err != nil {
					t.Fatalf("chunk2 RepairBatch N=%d C=%d: %v", n, c, err)
				}
				c2 := countBatchOutcomes(res2)
				logResubmitRow(t, fmt.Sprintf("M3c-R2 N=%d C=%d", n, c), tot2, metrics, res2, c2)

				rem := peekAll(t, e.b, e.ns, q.entity(), bus.DeadLetter)
				t.Logf("M3c-R post-check N=%d C=%d: chunk2_locked=%d (want>=%d) dlq_remaining=%d (want=%d) chunk2_resub=%d chunk2_nf=%d",
					n, c, res2.Locked, n+c, len(rem), n, c2.resubmitted, c2.notFound)
			})

			t.Run(fmt.Sprintf("delete_N=%d_C=%d", n, bestDeleteC), func(t *testing.T) {
				c := bestDeleteC
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, n+2*c, fmt.Sprintf("m3c-d-n%d", n))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxDeleteBatch: c})
				defer restore()

				chunk1 := makeDeleteItems(msgs, n, c)
				res1, tot1, err := runMeasuredDelete(t, svc, metrics, e.ns, q.entity(), chunk1)
				if err != nil {
					t.Fatalf("chunk1 DeleteBatch N=%d C=%d: %v", n, c, err)
				}
				logDeleteRow(t, fmt.Sprintf("M3c-D1 N=%d C=%d", n, c), tot1, metrics, res1, countDeleteOutcomes(res1))

				chunk2 := makeDeleteItemsWithIndexOffset(msgs, n+c, c, n)
				res2, tot2, err := runMeasuredDelete(t, svc, metrics, e.ns, q.entity(), chunk2)
				if err != nil {
					t.Fatalf("chunk2 DeleteBatch N=%d C=%d: %v", n, c, err)
				}
				c2 := countDeleteOutcomes(res2)
				logDeleteRow(t, fmt.Sprintf("M3c-D2 N=%d C=%d", n, c), tot2, metrics, res2, c2)

				rem := peekAll(t, e.b, e.ns, q.entity(), bus.DeadLetter)
				t.Logf("M3c-D post-check N=%d C=%d: chunk2_locked=%d (want>=%d) dlq_remaining=%d (want=%d) chunk2_del=%d chunk2_nf=%d",
					n, c, res2.Locked, n+c, len(rem), n, c2.deleted, c2.notFound)
			})
		}
	})

	// Matrix 3d: ScanBatch=25 comparison at N in {200, 400} to measure RTT
	// savings on deep scans.
	t.Run("matrix3d_scanbatch_25", func(t *testing.T) {
		const sb = 25
		for _, n := range []int{200, 400} {
			t.Run(fmt.Sprintf("resubmit_N=%d_C=%d_SB=%d", n, bestResubmitC, sb), func(t *testing.T) {
				c := bestResubmitC
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, n+c, fmt.Sprintf("m3sb-r-n%d", n))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxBatch: c, ScanBatch: sb})
				defer restore()

				items := makeBatchItems(msgs, n, c)
				res, total, err := runMeasuredResubmit(t, svc, metrics, e.ns, q.entity(), items)
				if err != nil {
					t.Fatalf("RepairBatch N=%d C=%d SB=%d: %v", n, c, sb, err)
				}
				logResubmitRow(t, fmt.Sprintf("M3d N=%d C=%d SB=%d", n, c, sb), total, metrics, res, countBatchOutcomes(res))
			})

			t.Run(fmt.Sprintf("delete_N=%d_C=%d_SB=%d", n, bestDeleteC, sb), func(t *testing.T) {
				c := bestDeleteC
				e.drainAll(t, q)
				t.Cleanup(func() { e.drainAll(t, q) })
				msgs := seedBulkDLQ(t, e, q, n+c, fmt.Sprintf("m3sb-d-n%d", n))
				restore := bus.SetMeasureLimits(bus.MeasureLimits{MaxDeleteBatch: c, ScanBatch: sb})
				defer restore()

				items := makeDeleteItems(msgs, n, c)
				res, total, err := runMeasuredDelete(t, svc, metrics, e.ns, q.entity(), items)
				if err != nil {
					t.Fatalf("DeleteBatch N=%d C=%d SB=%d: %v", n, c, sb, err)
				}
				logDeleteRow(t, fmt.Sprintf("M3d N=%d C=%d SB=%d", n, c, sb), total, metrics, res, countDeleteOutcomes(res))
			})
		}
	})
}

func runMeasuredResubmit(t *testing.T, svc *bus.Service, m *azure.BulkMetrics, ns bus.Namespace, ent bus.Entity, items []bus.BatchItem) (bus.BatchResult, time.Duration, error) {
	t.Helper()
	m.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), measureCallTimeout)
	defer cancel()
	start := time.Now()
	res, err := svc.RepairBatch(ctx, bus.BatchRequest{
		Namespace: ns, Entity: ent, SubQueue: bus.DeadLetter, Items: items,
	})
	return res, time.Since(start), err
}

func runMeasuredDelete(t *testing.T, svc *bus.Service, m *azure.BulkMetrics, ns bus.Namespace, ent bus.Entity, items []bus.DeleteItem) (bus.DeleteResult, time.Duration, error) {
	t.Helper()
	m.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), measureCallTimeout)
	defer cancel()
	start := time.Now()
	res, err := svc.DeleteBatch(ctx, bus.DeleteRequest{
		Namespace: ns, Entity: ent, SubQueue: bus.DeadLetter, Items: items,
	})
	return res, time.Since(start), err
}

func makeBatchItems(msgs []bus.Message, offset, count int) []bus.BatchItem {
	return makeBatchItemsWithIndexOffset(msgs, offset, count, offset)
}

func makeBatchItemsWithIndexOffset(msgs []bus.Message, msgOffset, count, indexStart int) []bus.BatchItem {
	items := make([]bus.BatchItem, count)
	for i := range count {
		items[i] = bus.BatchItem{
			SequenceNumber: msgs[msgOffset+i].SequenceNumber,
			Index:          indexStart + i,
		}
	}
	return items
}

func makeDeleteItems(msgs []bus.Message, offset, count int) []bus.DeleteItem {
	return makeDeleteItemsWithIndexOffset(msgs, offset, count, offset)
}

func makeDeleteItemsWithIndexOffset(msgs []bus.Message, msgOffset, count, indexStart int) []bus.DeleteItem {
	items := make([]bus.DeleteItem, count)
	for i := range count {
		items[i] = bus.DeleteItem{
			SequenceNumber: msgs[msgOffset+i].SequenceNumber,
			Index:          indexStart + i,
		}
	}
	return items
}

type batchCounts struct {
	resubmitted, lockLost, sendFailed, sendUncertain, cleanupPending, notFound, skipped int
}

func countBatchOutcomes(res bus.BatchResult) batchCounts {
	var c batchCounts
	for _, it := range res.Items {
		if it.Skipped != "" {
			c.skipped++
			continue
		}
		switch it.Outcome {
		case bus.Resubmitted:
			c.resubmitted++
		case bus.LockLost:
			c.lockLost++
		case bus.SendFailed:
			c.sendFailed++
		case bus.SendUncertain:
			c.sendUncertain++
		case bus.CleanupPending:
			c.cleanupPending++
		case bus.NotFound:
			c.notFound++
		}
	}
	return c
}

type deleteCounts struct {
	deleted, lockLost, completeFailed, notFound, skipped int
}

func countDeleteOutcomes(res bus.DeleteResult) deleteCounts {
	var c deleteCounts
	for _, it := range res.Items {
		if it.Skipped != "" {
			c.skipped++
			continue
		}
		switch it.Outcome {
		case bus.Deleted:
			c.deleted++
		case bus.LockLost:
			c.lockLost++
		case bus.CompleteFailed:
			c.completeFailed++
		case bus.NotFound:
			c.notFound++
		}
	}
	return c
}

func logResubmitRow(t *testing.T, label string, total time.Duration, m *azure.BulkMetrics, res bus.BatchResult, c batchCounts) {
	t.Helper()
	t.Logf("%-20s | total=%s precheck=%s(%d) scan=%s(rx=%d) abandon=%s(%d,err=%d) settle=%s(send=%s,comp=%s) close=%s | obsLock=%s minSendH=%s minCompH=%s minRaw=%s | resub=%d lockLost=%d unc=%d cln=%d fail=%d nf=%d skip=%d locked=%d abErr=%d",
		label, ms(total), ms(m.PrecheckWall()), m.PeekCalls,
		ms(m.ScanWall()), m.ReceiveCalls,
		ms(m.ScanAbandonWall()), m.ScanAbandonCalls, m.ScanAbandonErrs,
		ms(m.SettleWall()), ms(m.SendSum), ms(m.CompleteSum),
		ms(m.CloseWall),
		ms(m.ObservedLockDuration()), ms(m.MinSendHeadroom), ms(m.MinCompleteHeadroom), ms(m.MinRawLockLeft),
		c.resubmitted, c.lockLost, c.sendUncertain, c.cleanupPending, c.sendFailed, c.notFound, c.skipped,
		res.Locked, len(res.AbandonErrors))
}

func logDeleteRow(t *testing.T, label string, total time.Duration, m *azure.BulkMetrics, res bus.DeleteResult, c deleteCounts) {
	t.Helper()
	t.Logf("%-20s | total=%s precheck=%s(%d) scan=%s(rx=%d) abandon=%s(%d,err=%d) settle=%s(comp=%s) close=%s | obsLock=%s minCompH=%s minRaw=%s | del=%d lockLost=%d compFail=%d nf=%d skip=%d locked=%d abErr=%d",
		label, ms(total), ms(m.PrecheckWall()), m.PeekCalls,
		ms(m.ScanWall()), m.ReceiveCalls,
		ms(m.ScanAbandonWall()), m.ScanAbandonCalls, m.ScanAbandonErrs,
		ms(m.SettleWall()), ms(m.CompleteSum),
		ms(m.CloseWall),
		ms(m.ObservedLockDuration()), ms(m.MinCompleteHeadroom), ms(m.MinRawLockLeft),
		c.deleted, c.lockLost, c.completeFailed, c.notFound, c.skipped,
		res.Locked, len(res.AbandonErrors))
}

func ms(d time.Duration) string {
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// seedBulkDLQ sends count ~1 KB messages with sample application properties
// to l and dead-letters them concurrently (8 workers per batch of 25), then
// returns all DLQ messages in actual broker peek order.
func seedBulkDLQ(t *testing.T, e *azEnv, l loc, count int, tag string) []bus.Message {
	t.Helper()
	if !strings.HasPrefix(l.queue, e2ePrefix) {
		t.Fatalf("seedBulkDLQ refuses non-e2e queue %q", l.queue)
	}
	ctx, cancel := context.WithTimeout(context.Background(), measureSeedTimeout)
	defer cancel()

	// 1. Send count ~1 KB messages in AMQP batches.
	sender, err := e.sdk.NewSender(l.queue, nil)
	if err != nil {
		t.Fatalf("seedBulkDLQ sender: %v", err)
	}
	defer sender.Close(context.Background())

	pad := strings.Repeat("x", measureBodyPadSize)
	batch, err := sender.NewMessageBatch(ctx, nil)
	if err != nil {
		t.Fatalf("seedBulkDLQ batch: %v", err)
	}
	ct := "application/json"
	subj := "OrderCreated"
	for i := range count {
		id := fmt.Sprintf("%s-%04d", tag, i)
		body := fmt.Appendf(nil, `{"id":%q,"seqIndex":%d,"pad":%q}`, id, i, pad)
		msg := &azservicebus.Message{
			MessageID:   &id,
			Body:        body,
			ContentType: &ct,
			Subject:     &subj,
			ApplicationProperties: map[string]any{
				"orderId":     id,
				"attempt":     int32(i % 5),
				"amountCents": int64(1000 + i),
				"priority":    i%2 == 0,
				"region":      "westeurope",
			},
		}
		if err := batch.AddMessage(msg, nil); errors.Is(err, azservicebus.ErrMessageTooLarge) {
			if err := sender.SendMessageBatch(ctx, batch, nil); err != nil {
				t.Fatalf("seedBulkDLQ send batch: %v", err)
			}
			if batch, err = sender.NewMessageBatch(ctx, nil); err != nil {
				t.Fatalf("seedBulkDLQ new batch: %v", err)
			}
			if err := batch.AddMessage(msg, nil); err != nil {
				t.Fatalf("seedBulkDLQ add after flush: %v", err)
			}
		} else if err != nil {
			t.Fatalf("seedBulkDLQ add: %v", err)
		}
	}
	if batch.NumMessages() > 0 {
		if err := sender.SendMessageBatch(ctx, batch, nil); err != nil {
			t.Fatalf("seedBulkDLQ send final batch: %v", err)
		}
	}

	// 2. Receive in batches of 25 and dead-letter concurrently (8 workers)
	// so locks never approach 30s even for 600 messages.
	rcv := e.receiver(t, l, nil)
	defer rcv.Close(context.Background())

	reason := "BulkSizingTest"
	desc := "seeded for bulk sizing measurement"
	dlOpts := &azservicebus.DeadLetterOptions{Reason: &reason, ErrorDescription: &desc}

	remaining := count
	for remaining > 0 {
		got, err := rcv.ReceiveMessages(ctx, min(remaining, 25), nil)
		if err != nil {
			t.Fatalf("seedBulkDLQ receive (%d left): %v", remaining, err)
		}
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		errs := make([]error, len(got))
		for i, rm := range got {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				errs[i] = rcv.DeadLetterMessage(ctx, rm, dlOpts)
			}()
		}
		wg.Wait()
		for _, dlErr := range errs {
			if dlErr != nil {
				t.Fatalf("seedBulkDLQ dead-letter: %v", dlErr)
			}
		}
		remaining -= len(got)
	}

	// 3. Peek all DLQ messages so caller gets exact broker sequence order.
	var msgs []bus.Message
	eventually(t, 15*time.Second, func() string {
		msgs = peekAll(t, e.b, e.ns, l.entity(), bus.DeadLetter)
		if len(msgs) != count {
			return fmt.Sprintf("seedBulkDLQ peeked %d, want %d", len(msgs), count)
		}
		return ""
	})
	return msgs
}
