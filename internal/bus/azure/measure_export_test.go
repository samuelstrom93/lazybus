//go:build azure

package azure

import (
	"context"
	"sync"
	"time"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// BulkMetrics captures fine-grained phase timings and lock headroom for one
// RepairBatch or DeleteBatch call through the real bus.Service + azure driver.
type BulkMetrics struct {
	mu sync.Mutex
	bulkMetricsData
}

type bulkMetricsData struct {
	// Guard (TargetInfo)
	GuardCalls int
	GuardWall  time.Duration

	// Precheck (Peek)
	PeekCalls int
	firstPeek time.Time
	lastPeek  time.Time
	PeekSum   time.Duration

	// Open receiver
	OpenWall time.Duration

	// Scan (Receive loop)
	ReceiveCalls      int
	ReceivedMsgs      int
	firstReceiveStart time.Time
	firstReceiveEnd   time.Time
	lastReceiveEnd    time.Time
	FirstLockedUntil  time.Time

	// endScan abandons (before settle starts)
	ScanAbandonCalls int
	ScanAbandonErrs  int
	firstScanAbandon time.Time
	lastScanAbandon  time.Time

	// Settle (Send + Complete)
	settleStarted      bool
	firstSettleStart   time.Time
	lastSettleEnd      time.Time
	SendCalls          int
	SendSum            time.Duration
	FirstSendDur       time.Duration
	MaxSendDur         time.Duration
	CompleteCalls      int
	CompleteSum        time.Duration
	FirstCompleteDur   time.Duration
	MaxCompleteDur     time.Duration
	SettleAbandonCalls int
	SettleAbandonErrs  int

	// Lock headroom: LockedUntil - LockMargin - opStart
	hasSendHeadroom     bool
	MinSendHeadroom     time.Duration
	hasCompleteHeadroom bool
	MinCompleteHeadroom time.Duration
	hasRawLockLeft      bool
	MinRawLockLeft      time.Duration

	// Close receiver (includes releaseGrace when any abandon occurred)
	CloseWall time.Duration
}

// Reset clears all recorded metrics before the next measured call.
func (m *BulkMetrics) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bulkMetricsData = bulkMetricsData{}
}

// PrecheckWall returns wall time from first Peek start to last Peek end.
func (m *BulkMetrics) PrecheckWall() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firstPeek.IsZero() {
		return 0
	}
	return m.lastPeek.Sub(m.firstPeek)
}

// ScanWall returns wall time from first Receive start to last Receive end.
func (m *BulkMetrics) ScanWall() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firstReceiveStart.IsZero() {
		return 0
	}
	return m.lastReceiveEnd.Sub(m.firstReceiveStart)
}

// ScanAbandonWall returns wall time of endScan's concurrent abandons.
func (m *BulkMetrics) ScanAbandonWall() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firstScanAbandon.IsZero() {
		return 0
	}
	return m.lastScanAbandon.Sub(m.firstScanAbandon)
}

// SettleWall returns wall time from first Send/Complete start to last end.
func (m *BulkMetrics) SettleWall() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firstSettleStart.IsZero() {
		return 0
	}
	return m.lastSettleEnd.Sub(m.firstSettleStart)
}

// ObservedLockDuration returns LockedUntil - firstReceiveEnd for the first
// locked message (sanity check for broker LockDuration and local clock skew).
func (m *BulkMetrics) ObservedLockDuration() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FirstLockedUntil.IsZero() || m.firstReceiveEnd.IsZero() {
		return 0
	}
	return m.FirstLockedUntil.Sub(m.firstReceiveEnd)
}

// MinHeadroom returns the tighter of MinSendHeadroom and MinCompleteHeadroom,
// or false if neither ran.
func (m *BulkMetrics) MinHeadroom() (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.hasSendHeadroom && m.hasCompleteHeadroom:
		return min(m.MinSendHeadroom, m.MinCompleteHeadroom), true
	case m.hasSendHeadroom:
		return m.MinSendHeadroom, true
	case m.hasCompleteHeadroom:
		return m.MinCompleteHeadroom, true
	default:
		return 0, false
	}
}

// NewMeasuredService returns a bus.Service backed by b's real Azure driver
// wrapped with timing and lock-headroom instrumentation.
func NewMeasuredService(b *Backend) (*bus.Service, *BulkMetrics) {
	m := &BulkMetrics{}
	return bus.NewService(measuredDriver{inner: driver{b}, m: m}, nil, nil), m
}

type measuredDriver struct {
	inner driver
	m     *BulkMetrics
}

func (d measuredDriver) Peek(ctx context.Context, req bus.PeekRequest) ([]bus.Message, error) {
	start := time.Now()
	msgs, err := d.inner.Peek(ctx, req)
	end := time.Now()
	d.m.mu.Lock()
	if d.m.firstPeek.IsZero() {
		d.m.firstPeek = start
	}
	d.m.lastPeek = end
	d.m.PeekCalls++
	d.m.PeekSum += end.Sub(start)
	d.m.mu.Unlock()
	return msgs, err
}

func (d measuredDriver) TargetInfo(ctx context.Context, ns bus.Namespace, t bus.Target) (bus.TargetInfo, error) {
	start := time.Now()
	info, err := d.inner.TargetInfo(ctx, ns, t)
	dur := time.Since(start)
	d.m.mu.Lock()
	d.m.GuardCalls++
	d.m.GuardWall += dur
	d.m.mu.Unlock()
	return info, err
}

func (d measuredDriver) DeadLetterReceiver(ctx context.Context, ns bus.Namespace, e bus.Entity) (bus.DeadLetterReceiver, error) {
	start := time.Now()
	rcv, err := d.inner.DeadLetterReceiver(ctx, ns, e)
	dur := time.Since(start)
	d.m.mu.Lock()
	d.m.OpenWall += dur
	d.m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &measuredReceiver{inner: rcv, m: d.m}, nil
}

func (d measuredDriver) Send(ctx context.Context, ns bus.Namespace, t bus.Target, original bus.Locked, messageID string, edits bus.Edits) (bool, error) {
	start := time.Now()
	lu := original.LockedUntil()
	def, err := d.inner.Send(ctx, ns, t, original, messageID, edits)
	end := time.Now()
	dur := end.Sub(start)
	d.m.mu.Lock()
	d.m.settleStarted = true
	if d.m.firstSettleStart.IsZero() {
		d.m.firstSettleStart = start
	}
	d.m.lastSettleEnd = end
	d.m.SendCalls++
	d.m.SendSum += dur
	if d.m.SendCalls == 1 {
		d.m.FirstSendDur = dur
	}
	if dur > d.m.MaxSendDur {
		d.m.MaxSendDur = dur
	}
	if !lu.IsZero() {
		h := lu.Add(-bus.LockMargin).Sub(start)
		if !d.m.hasSendHeadroom || h < d.m.MinSendHeadroom {
			d.m.MinSendHeadroom = h
			d.m.hasSendHeadroom = true
		}
	}
	d.m.mu.Unlock()
	return def, err
}

type measuredReceiver struct {
	inner bus.DeadLetterReceiver
	m     *BulkMetrics
}

func (r *measuredReceiver) Receive(ctx context.Context, max int) ([]bus.Locked, error) {
	start := time.Now()
	got, err := r.inner.Receive(ctx, max)
	end := time.Now()
	r.m.mu.Lock()
	if r.m.firstReceiveStart.IsZero() {
		r.m.firstReceiveStart = start
		r.m.firstReceiveEnd = end
	}
	r.m.lastReceiveEnd = end
	r.m.ReceiveCalls++
	r.m.ReceivedMsgs += len(got)
	if r.m.FirstLockedUntil.IsZero() && len(got) > 0 {
		r.m.FirstLockedUntil = got[0].LockedUntil()
	}
	r.m.mu.Unlock()
	return got, err
}

func (r *measuredReceiver) Abandon(ctx context.Context, m bus.Locked) error {
	start := time.Now()
	err := r.inner.Abandon(ctx, m)
	end := time.Now()
	r.m.mu.Lock()
	if !r.m.settleStarted {
		if r.m.firstScanAbandon.IsZero() || start.Before(r.m.firstScanAbandon) {
			r.m.firstScanAbandon = start
		}
		if end.After(r.m.lastScanAbandon) {
			r.m.lastScanAbandon = end
		}
		r.m.ScanAbandonCalls++
		if err != nil {
			r.m.ScanAbandonErrs++
		}
	} else {
		r.m.SettleAbandonCalls++
		if err != nil {
			r.m.SettleAbandonErrs++
		}
	}
	r.m.mu.Unlock()
	return err
}

func (r *measuredReceiver) Complete(ctx context.Context, m bus.Locked) error {
	start := time.Now()
	lu := m.LockedUntil()
	err := r.inner.Complete(ctx, m)
	end := time.Now()
	dur := end.Sub(start)
	r.m.mu.Lock()
	r.m.settleStarted = true
	if r.m.firstSettleStart.IsZero() {
		r.m.firstSettleStart = start
	}
	r.m.lastSettleEnd = end
	r.m.CompleteCalls++
	r.m.CompleteSum += dur
	if r.m.CompleteCalls == 1 {
		r.m.FirstCompleteDur = dur
	}
	if dur > r.m.MaxCompleteDur {
		d := dur
		r.m.MaxCompleteDur = d
	}
	if !lu.IsZero() {
		h := lu.Add(-bus.LockMargin).Sub(start)
		if !r.m.hasCompleteHeadroom || h < r.m.MinCompleteHeadroom {
			r.m.MinCompleteHeadroom = h
			r.m.hasCompleteHeadroom = true
		}
		raw := lu.Sub(end)
		if !r.m.hasRawLockLeft || raw < r.m.MinRawLockLeft {
			r.m.MinRawLockLeft = raw
			r.m.hasRawLockLeft = true
		}
	}
	r.m.mu.Unlock()
	return err
}

func (r *measuredReceiver) Close(ctx context.Context) error {
	start := time.Now()
	err := r.inner.Close(ctx)
	dur := time.Since(start)
	r.m.mu.Lock()
	r.m.CloseWall += dur
	r.m.mu.Unlock()
	return err
}
