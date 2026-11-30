//go:build azure

package bus

import "sync"

// MeasureLimits overrides batch and scan limits for real-namespace sizing
// measurements (internal/bus/azure/measure_bulk_test.go). Zero fields keep
// the production constants in effect. Compiled only with -tags azure.
type MeasureLimits struct {
	MaxBatch       int
	MaxDeleteBatch int
	ScanBatch      int
}

var (
	measureMu     sync.RWMutex
	measureLimits MeasureLimits
)

// SetMeasureLimits applies l for subsequent Service calls and returns a
// function that restores the previous limits.
func SetMeasureLimits(l MeasureLimits) func() {
	measureMu.Lock()
	prev := measureLimits
	measureLimits = l
	measureMu.Unlock()
	return func() {
		measureMu.Lock()
		measureLimits = prev
		measureMu.Unlock()
	}
}

func (s *Service) batchLimit() int {
	measureMu.RLock()
	v := measureLimits.MaxBatch
	measureMu.RUnlock()
	if v > 0 {
		return v
	}
	return MaxBatch
}

func (s *Service) deleteBatchLimit() int {
	measureMu.RLock()
	v := measureLimits.MaxDeleteBatch
	measureMu.RUnlock()
	if v > 0 {
		return v
	}
	return MaxDeleteBatch
}

func (s *Service) scanBatchSize() int {
	measureMu.RLock()
	v := measureLimits.ScanBatch
	measureMu.RUnlock()
	if v > 0 {
		return v
	}
	return ScanBatch
}
