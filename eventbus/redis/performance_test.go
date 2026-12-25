package redis

import (
	"context"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/redis/go-redis/v9"
)

type emptyClaimClient struct {
	redis.UniversalClient
	claims int
	reads  int
}

func (p *emptyClaimClient) XAutoClaim(ctx context.Context, _ *redis.XAutoClaimArgs) *redis.XAutoClaimCmd {
	p.claims++
	cmd := redis.NewXAutoClaimCmd(ctx)
	cmd.SetVal(nil, "0-0")
	return cmd
}

func (p *emptyClaimClient) XReadGroup(context.Context, *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	p.reads++
	return redis.NewXStreamSliceCmdResult(nil, redis.Nil)
}

func TestEmptyClaimInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			client = &emptyClaimClient{}
			b      = &Eventbus{opts: &options{client: client}}
			c      = &consumer{eb: b, ctx: t.Context(), ready: make(chan struct{})}
			r      = &groupReader{consumer: c, cursor: "0-0"}
		)
		for range 100 {
			if err := r.read(); !errors.Is(err, redis.Nil) {
				t.Fatal(err)
			}
		}
		if client.claims != 1 || client.reads != 100 {
			t.Fatal(client.claims, client.reads)
		}
		time.Sleep(emptyClaimInterval)
		if err := r.read(); !errors.Is(err, redis.Nil) || client.claims != 2 {
			t.Fatal(client.claims, err)
		}
	})
}

func TestDeliveryResetsRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			ticker *time.Ticker
			r      = &groupReader{}
			sub    = &subscription{ctx: t.Context(), handler: func(context.Context, *eventbus.Event) error {
				time.Sleep(claimIdle / 4)
				return nil
			}}
		)
		defer r.worker.Close()
		// An early tick would attempt to use the absent Redis client.
		if ok, err := r.deliver("1-0", sub, &eventbus.Event{}); !ok || err != nil {
			t.Fatal(ok, err)
		}
		ticker = r.renewal
		time.Sleep(claimIdle)
		if ok, err := r.deliver("2-0", sub, &eventbus.Event{}); !ok || err != nil || r.renewal != ticker {
			t.Fatal(ok, err)
		}
	})
}

type claimPageClient struct {
	pagedClient
	blocks []time.Duration
}

func (p *claimPageClient) XReadGroup(_ context.Context, args *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	p.blocks = append(p.blocks, args.Block)
	if args.Block > 0 {
		time.Sleep(args.Block)
	}
	return redis.NewXStreamSliceCmdResult(nil, redis.Nil)
}

func TestClaimPagesPollFreshBetweenBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			client = &claimPageClient{}
			b      = &Eventbus{opts: &options{client: client}}
			c      = &consumer{eb: b, ctx: t.Context(), ready: make(chan struct{})}
			r      = &groupReader{consumer: c, cursor: "0-0"}
			start  = time.Now()
		)
		for range 2*maxClaimBurst + 1 {
			if err := r.read(); !errors.Is(err, redis.Nil) {
				t.Fatal(err)
			}
		}
		if len(client.starts) != 2*maxClaimBurst+1 || len(client.blocks) != len(client.starts) || time.Since(start) != 100*time.Millisecond {
			t.Fatal(client.starts, client.blocks, time.Since(start))
		}
		for i, block := range client.blocks {
			if (i+1)%maxClaimBurst == 0 {
				if block != 50*time.Millisecond {
					t.Fatal("missing blocking read", i, block)
				}
			} else if block >= 0 {
				t.Fatal("unexpected blocking read", i, block)
			}
		}
	})
}

func TestTrimSkipsPendingBeyondTruncatedRange(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		ctx    = t.Context()
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
		ids    = make([]string, 45)
	)
	if err := cl.XGroupCreateMkStream(ctx, stream, group, "0").Err(); err != nil {
		t.Fatal(err)
	}
	for i := range ids {
		ids[i] = "1-" + strconv.Itoa(i+1)
		if err := cl.XAdd(ctx, &redis.XAddArgs{Stream: stream, ID: ids[i], Values: map[string]any{"payload": "x"}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := cl.XReadGroup(ctx, &redis.XReadGroupArgs{Streams: []string{stream, ">"}, Group: group, Consumer: "reader", Count: 40}).Err(); err != nil {
		t.Fatal(err)
	}
	// Deleted entries can still occupy the first 17 pending positions.
	if err := cl.XDel(ctx, stream, ids[1:30]...).Err(); err != nil {
		t.Fatal(err)
	}
	if err := cl.XAck(ctx, stream, group, ids[30:32]...).Err(); err != nil {
		t.Fatal(err)
	}
	if err := publishScript.Run(ctx, cl, []string{stream}, "2-0", "new", "a", group, "", 1).Err(); err != nil {
		t.Fatal(err)
	}
	var (
		entries, err = cl.XRange(ctx, stream, "-", "2-0").Result()
		want         = append([]string{ids[0]}, ids[32:]...)
	)
	if err != nil || len(entries) != len(want) {
		t.Fatal(len(entries), err)
	}
	for i, entry := range entries {
		if entry.ID != want[i] {
			t.Fatal("lost pending or unread entry", entry.ID, want[i])
		}
	}
}
