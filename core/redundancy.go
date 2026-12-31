package core

import (
	"fmt"

	"go.lumeweb.com/portal/config"
)

// SealedFootprint is the narrow view of a finalized object that the redundancy gate reads.
// The SDK's *Object satisfies it directly; tests substitute controlled footprints because
// native handles cache sizes and cannot be fabricated under mock SDKs.
type SealedFootprint interface {
	Size() uint64
	EncodedSize() uint64
}

// CheckSealedRedundancy fails closed when any footprint's encoded size is below the configured
// (DataShards+ParityShards)/DataShards expansion; it is the single threshold formula shared by
// every store path. Nil config, zero data shards, and zero-size objects skip the check.
func CheckSealedRedundancy(coreCfg *config.Config, footprints []SealedFootprint) error {
	if coreCfg == nil {
		return nil
	}
	siaCfg := coreCfg.Core.Storage.Sia
	if siaCfg.DataShards == 0 {
		return nil
	}
	threshold := float64(int(siaCfg.DataShards)+int(siaCfg.ParityShards)) / float64(int(siaCfg.DataShards))
	for i, obj := range footprints {
		size := obj.Size()
		if size == 0 {
			continue
		}
		ratio := float64(obj.EncodedSize()) / float64(size)
		if ratio < threshold {
			return NewRenterError(ErrKeyInsufficientRedundancy,
				fmt.Errorf("%w: object %d occupies %d encoded bytes for %d raw bytes (ratio %.2f, required %.2f)",
					ErrInsufficientRedundancy, i, obj.EncodedSize(), size, ratio, threshold))
		}
	}
	return nil
}
