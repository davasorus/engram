//go:build integration

package store_test

import (
	"testing"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/storetest"
)

func TestPostgresStoreContract(t *testing.T) {
	storetest.RunStoreContract(t, func(t *testing.T) core.Store {
		st, done := startPG(t)
		t.Cleanup(done)
		return st
	})
}
