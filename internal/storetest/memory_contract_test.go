package storetest

import (
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestMemoryStoreContract(t *testing.T) {
	RunStoreContract(t, func(t *testing.T) core.Store {
		return New()
	})
}
