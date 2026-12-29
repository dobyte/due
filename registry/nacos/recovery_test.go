package nacos

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

type testNaming struct {
	naming_client.INamingClient
	param       *vo.SubscribeParam
	selectFn    func() ([]model.Instance, error)
	unsubscribe func() error
}

func (c *testNaming) Subscribe(p *vo.SubscribeParam) error { c.param = p; return nil }
func (c *testNaming) Unsubscribe(*vo.SubscribeParam) error {
	if c.unsubscribe != nil {
		return c.unsubscribe()
	}
	return nil
}
func (c *testNaming) SelectInstances(vo.SelectInstancesParam) ([]model.Instance, error) {
	return c.selectFn()
}
func testHosts(id string, weight float64) []model.Instance {
	return []model.Instance{{Healthy: true, Enable: true, Weight: weight, Metadata: map[string]string{
		metaFieldID: id, metaFieldName: "mesh", metaFieldKind: "mesh", metaFieldState: "work",
		metaFieldEndpoint: "grpc://127.0.0.1:9000", metaFieldWeight: "10", metaFieldMetadata: `{"k":"v"}`,
	}}}
}

func TestInvalidRoutingMetadataKeepsSnapshot(t *testing.T) {
	good := testHosts("good", 1)
	good[0].Metadata[metaFieldEndpoint] = "grpc://[::1]:9000?is_secure=true"
	previous, err := parseInstances("mesh", good)
	if err != nil {
		t.Fatal(err)
	}
	wm := newWatcherMgr(&Registry{}, "mesh", previous)
	for _, tc := range []struct{ field, value string }{
		{metaFieldState, "unknown"}, {metaFieldKind, "gate"}, {metaFieldName, "node"},
		{metaFieldID, " "}, {metaFieldName, ""}, {metaFieldKind, ""}, {metaFieldState, ""},
		{metaFieldEndpoint, ""}, {metaFieldEndpoint, "grpc://:9000"},
		{metaFieldEndpoint, "grpc://host"}, {metaFieldEndpoint, "grpc://host:0"},
		{metaFieldEndpoint, "grpc://host:65536"}, {metaFieldEndpoint, "bad"},
		{metaFieldEndpoint, "grpc://host:80:90"},
	} {
		bad := testHosts("bad", 1)
		bad[0].Metadata[tc.field] = tc.value
		if _, err := parseInstances("mesh", bad); !errors.Is(err, errors.ErrAllInstancesParseFailed) {
			t.Fatalf("invalid %s %q accepted: %v", tc.field, tc.value, err)
		}
		wm.callback(bad, nil)
		if got, err := wm.services(); err != nil || len(got) != 1 || got[0].ID != "good" {
			t.Fatalf("invalid metadata replaced the previous snapshot: %v, %v", got, err)
		}
		if got, err := parseInstances("mesh", append(bad, good...)); err != nil || len(got) != 1 || got[0].ID != "good" {
			t.Fatalf("mixed snapshot = %v, %v", got, err)
		}
	}
}

func TestRegisterRejectsInvalidMetadata(t *testing.T) {
	r := NewRegistry(WithClient(&testNaming{}))
	defer r.Close()
	// The naming stub has no RegisterInstance implementation. Invalid
	// instances must fail locally before attempting an SDK operation.
	for _, ins := range []*registry.ServiceInstance{
		nil,
		{Name: "mesh", Kind: "mesh", State: "work", Endpoint: "grpc://host:9000"},
		{ID: "a", Name: "mesh", Kind: "mesh", State: "work", Endpoint: "grpc://host:0"},
	} {
		if err := r.Register(t.Context(), ins); err == nil {
			t.Fatalf("accepted invalid registration: %+v", ins)
		}
	}
}

func TestSubscribeBeforeSnapshot(t *testing.T) {
	c := &testNaming{}
	c.selectFn = func() ([]model.Instance, error) {
		if c.param == nil {
			return testHosts("before", 1), nil
		}
		c.param.SubscribeCallback(testHosts("during", 3), nil)
		return testHosts("stale", 1), nil
	}
	r := NewRegistry(WithClient(c))
	defer r.Close()
	a, err := r.Watch(t.Context(), "mesh")
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Watch(t.Context(), "mesh")
	if err != nil {
		t.Fatal(err)
	}
	x, err := a.Next()
	if err != nil || len(x) != 1 || x[0].ID != "during" || x[0].Weight != 3 {
		t.Fatal(x, err)
	}
	b.Next()
	c.param.SubscribeCallback(testHosts("after", 2), nil)
	x, _ = a.Next()
	x[0].Metadata["k"] = "other"
	y, _ := b.Next()
	if y[0].Metadata["k"] != "v" {
		t.Fatal("shared watcher snapshot")
	}
	c.param.SubscribeCallback(testHosts("zero", 0), nil)
	if z, err := a.Next(); err != nil || len(z) != 0 {
		t.Fatal(z, err)
	}
}

func TestRegistryReconcileAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			calls   atomic.Int32
			failure = errors.New("cleanup failed")
			c       = &testNaming{unsubscribe: func() error { return failure }}
		)
		c.selectFn = func() ([]model.Instance, error) {
			if calls.Add(1) == 1 {
				return testHosts("old", 1), nil
			}
			return testHosts("new", 1), nil
		}
		r := NewRegistry(WithClient(c))
		w, err := r.Watch(t.Context(), "mesh")
		if err != nil {
			t.Fatal(err)
		}
		w.Next()
		c.param.SubscribeCallback(nil, errors.New("temporary"))
		time.Sleep(11 * time.Second)
		if x, e := w.Next(); e != nil || x[0].ID != "new" {
			t.Fatal(x, e)
		}
		if e := w.Stop(); !errors.Is(e, failure) {
			t.Fatal(e)
		}
		if e := r.Close(); !errors.Is(e, failure) {
			t.Fatal(e)
		}
	})
}

func TestRegistryCanceledWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		c := &testNaming{selectFn: func() ([]model.Instance, error) { <-release; return nil, nil }}
		r := NewRegistry(WithClient(c))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, e := r.Services(ctx, "mesh"); !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal(e)
		}
		if _, e := r.Services(ctx, "mesh"); !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal(e)
		}
		ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
		defer cancel2()
		if _, e := r.Watch(ctx2, "mesh"); !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal(e)
		}
		close(release)
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRegistryRetriesConstruction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			calls int
			r     = NewRegistry(WithUrls())
		)
		r.create = func() (naming_client.INamingClient, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("temporary")
			}
			return &testNaming{selectFn: func() ([]model.Instance, error) { return nil, nil }}, nil
		}
		for range 2 {
			if _, err := r.Services(t.Context(), "mesh"); err == nil {
				t.Fatal("expected failure")
			}
		}
		if calls != 1 {
			t.Fatal(calls)
		}
		time.Sleep(time.Second)
		if _, err := r.Services(t.Context(), "mesh"); err != nil {
			t.Fatal(err)
		}
		r.Close()
	})
}

func TestStopUnblocksBeforeUnsubscribe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			release = make(chan struct{})
			c       = &testNaming{
				selectFn:    func() ([]model.Instance, error) { return testHosts("a", 1), nil },
				unsubscribe: func() error { <-release; return nil },
			}
			r = NewRegistry(WithClient(c))
		)
		w, err := r.Watch(t.Context(), "mesh")
		if err != nil {
			t.Fatal(err)
		}
		w.Next()
		done := make(chan error, 1)
		go func() { _, e := w.Next(); done <- e }()
		synctest.Wait()
		if err := w.Stop(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, errors.ErrWatcherStopped) {
			t.Fatal(err)
		}
		if _, err := w.Next(); !errors.Is(err, errors.ErrWatcherStopped) {
			t.Fatal(err)
		}
		close(release)
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestServiceScopeAndStateCompatibility(t *testing.T) {
	hosts := testHosts("id", 1)
	if _, err := parseInstances("node", hosts); !errors.Is(err, errors.ErrAllInstancesParseFailed) {
		t.Fatalf("wrong service accepted: %v", err)
	}
	for _, state := range []string{"work", "busy", "hang", "shut"} {
		hosts[0].Metadata[metaFieldState] = state
		if _, err := parseInstances("mesh", hosts); err != nil {
			t.Fatal(err)
		}
	}
	hosts[0].Metadata[metaFieldName] = "custom"
	hosts[0].Metadata[metaFieldState] = "active"
	if _, err := parseInstances("custom", hosts); err != nil {
		t.Fatal(err)
	}
}
