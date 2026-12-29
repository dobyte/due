package node

import (
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/link"
	"github.com/dobyte/due/v2/registry"
)

func TestMissingEndpointKeepsLocalDrainWait(t *testing.T) {
	var (
		directory = &watchRegistry{instances: []*registry.ServiceInstance{{
			ID: "remote", Name: "node", Kind: cluster.Node.String(), Alias: "room", State: cluster.Work.String(),
			Endpoint: "drpc://127.0.0.1:1", Routes: []registry.Route{{ID: 7, Stateful: true}},
		}}, done: make(chan struct{})}
		deadline = time.Now().Add(2 * time.Second)
	)
	n, locator, _ := stubNode(t, WithRegistry(directory), WithName("room"), WithID("local"))
	locator.nid = "local"
	setWorking(n)
	linker := n.proxy.nodeLinker
	linker.WatchClusterInstance()
	defer linker.Close()
	defer close(directory.done)
	for !linker.HasNode("remote") {
		if time.Now().After(deadline) {
			t.Fatal("route not installed")
		}
		time.Sleep(time.Millisecond)
	}
	if err := n.proxy.BindNode(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	n.state.Store(int32(cluster.Hang))
	for range 2 {
		err := linker.Deliver(t.Context(), &link.DeliverArgs{UID: 7, Route: 7, Buffer: []byte{1}})
		if !errors.Is(err, errors.ErrNotFoundEndpoint) || n.counter.Load() != 1 || n.getState() != cluster.Hang {
			t.Fatal("lost local wait", err, n.counter.Load(), n.getState())
		}
	}
	locator.nid = ""
	if err := n.proxy.UnbindNode(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	if n.counter.Load() != 0 || n.getState() != cluster.Shut {
		t.Fatal("unbind did not finish drain")
	}
	select {
	case <-n.done:
	default:
		t.Fatal("drain waiter not released")
	}
}
