package redis

import (
	"context"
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
