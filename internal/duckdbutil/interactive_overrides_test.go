package duckdbutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The interactive temp limit is laptop-sized; a large archive must be able to
// raise them, because a query that spills past max_temp_directory_size fails
// outright ("Out of Memory Error") instead of running slowly.
func TestInteractivePolicyWithOverrides(t *testing.T) {
	assertions := assert.New(t)
	base := InteractivePolicy("/tmp/spill")
	assertions.True(ValidSize(base.MemoryLimit), base.MemoryLimit)
	assertions.Equal("2GB", base.MaxTempDirectorySize)

	got := InteractivePolicyWithOverrides("/tmp/spill", InteractiveOverrides{
		MemoryLimit:          "8GB",
		Threads:              8,
		MaxTempDirectorySize: "40GB",
	})
	assertions.Equal("8GB", got.MemoryLimit)
	assertions.Equal(8, got.Threads)
	assertions.Equal("40GB", got.MaxTempDirectorySize)
	assertions.Equal("/tmp/spill", got.TempDirectory)

	// Zero values leave the defaults intact.
	unchanged := InteractivePolicyWithOverrides("/tmp/spill", InteractiveOverrides{})
	assertions.True(ValidSize(unchanged.MemoryLimit), unchanged.MemoryLimit)
	assertions.Equal(base.Threads, unchanged.Threads)
	assertions.Equal(base.TempDirectory, unchanged.TempDirectory)
	assertions.Equal(base.MaxTempDirectorySize, unchanged.MaxTempDirectorySize)
}
