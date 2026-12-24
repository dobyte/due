package backend

import (
	"testing"

	"google.golang.org/grpc/resolver"
)

func TestReconcilerBoundsScratch(t *testing.T) {
	var r Reconciler
	// Empty endpoints exercise the workspace without creating SubConns.
	syncSize := func(n int) {
		r.Sync(resolver.State{Endpoints: make([]resolver.Endpoint, n)}, nil, nil, nil, nil)
	}
	syncSize(maxCachedEndpoints + 1)
	if r.pending != nil {
		t.Fatal("retained oversized workspace")
	}
	syncSize(maxCachedEndpoints)
	if r.pending == nil || len(r.pending) != 0 {
		t.Fatal("missing or nonempty reusable workspace")
	}
	syncSize(0)
	if r.pending != nil {
		t.Fatal("empty state retained workspace")
	}
}
