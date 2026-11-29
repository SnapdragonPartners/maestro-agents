package blobtest_test

import (
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/blobtest"
)

func TestMemory(t *testing.T) {
	blobtest.Run(t, func(*testing.T) pgstore.Blobs { return blobtest.NewMemory() }, "test/")
}
