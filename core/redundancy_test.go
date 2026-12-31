package core

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.lumeweb.com/portal/config"
)

// stubFootprint supplies controlled sizes to the shared redundancy helper.
type stubFootprint struct {
	size    uint64
	encoded uint64
}

func (f stubFootprint) Size() uint64        { return f.size }
func (f stubFootprint) EncodedSize() uint64 { return f.encoded }

func redundancyTestConfig(dataShards, parityShards uint8) *config.Config {
	return &config.Config{
		Core: config.CoreConfig{
			Storage: config.StorageConfig{
				Sia: config.SiaConfig{DataShards: dataShards, ParityShards: parityShards},
			},
		},
	}
}

func TestCheckSealedRedundancy_NilConfigSkips(t *testing.T) {
	require.NoError(t, CheckSealedRedundancy(nil, []SealedFootprint{stubFootprint{size: 100, encoded: 100}}))
}

func TestCheckSealedRedundancy_UnconfiguredShardsSkip(t *testing.T) {
	require.NoError(t, CheckSealedRedundancy(redundancyTestConfig(0, 0), []SealedFootprint{stubFootprint{size: 100, encoded: 100}}))
}

func TestCheckSealedRedundancy_ZeroSizeObjectSkips(t *testing.T) {
	require.NoError(t, CheckSealedRedundancy(redundancyTestConfig(10, 20), []SealedFootprint{stubFootprint{}}))
}

func TestCheckSealedRedundancy_BelowExpansionFailsClosed(t *testing.T) {
	err := CheckSealedRedundancy(redundancyTestConfig(10, 20), []SealedFootprint{stubFootprint{size: 100, encoded: 299}})
	require.Error(t, err)
	// The renter error key is asserted in service/redundancy_gate_test.go; other core tests
	// reset the global registry, so only the unwrap sentinel is checked here.
	assert.True(t, errors.Is(err, ErrInsufficientRedundancy))

	// The boundary itself passes: exactly the configured ratio is compliant.
	require.NoError(t, CheckSealedRedundancy(redundancyTestConfig(10, 20), []SealedFootprint{stubFootprint{size: 100, encoded: 300}}))
}

func TestCheckSealedRedundancy_BatchFailsOnAnyMiss(t *testing.T) {
	err := CheckSealedRedundancy(redundancyTestConfig(10, 20), []SealedFootprint{
		stubFootprint{size: 100, encoded: 300},
		stubFootprint{size: 100, encoded: 200},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInsufficientRedundancy))
}
