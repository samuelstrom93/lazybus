//go:build !azure

package bus

func (s *Service) batchLimit() int       { return MaxBatch }
func (s *Service) deleteBatchLimit() int { return MaxDeleteBatch }
func (s *Service) scanBatchSize() int    { return ScanBatch }
