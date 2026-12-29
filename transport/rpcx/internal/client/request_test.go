package client

import (
	"context"
	"strconv"
	"testing"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

func TestAttemptCanceledAfterEncoding(t *testing.T) {
	builder, err := NewBuilder(t.Context(), &Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer builder.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	payload, err := builder.encode(ctx, 77)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := share.Codecs[protocol.MsgPack].Encode(payload); !errors.Is(err, context.Canceled) {
		t.Fatalf("expired attempt returned %v", err)
	}
	builder.dialOpts.SerializeType = protocol.JSON
	if value, err := builder.encode(t.Context(), 77); err != nil || value != 77 {
		t.Fatal("non-MessagePack arguments changed")
	}
}

func TestNilAndAliasedMetadata(t *testing.T) {
	for _, meta := range []map[string]string{nil, {share.ServerTimeout: "80"}} {
		parent := context.WithValue(t.Context(), share.ReqMetaDataKey, meta)
		ctx, merge := isolateMetadata(context.WithValue(parent, share.ResMetaDataKey, meta))
		if req := ctx.Value(share.ReqMetaDataKey).(map[string]string); req == nil || req[share.ServerTimeout] != "" {
			t.Fatalf("invalid request metadata: %v", req)
		}
		ctx.Value(share.ResMetaDataKey).(map[string]string)["result"] = "ok"
		merge()
		if meta != nil && (meta["result"] != "ok" || meta[share.ServerTimeout] != "80") {
			t.Fatalf("metadata after merge: %v", meta)
		}
	}
}

type hashPeers struct {
	cli.ServiceDiscovery
	peers []*cli.KVPair
}

func (p *hashPeers) GetServices() []*cli.KVPair { return p.peers }

func TestHashOrderAndMembership(t *testing.T) {
	var (
		a     = &cli.KVPair{Key: "tcp@a"}
		b     = &cli.KVPair{Key: "tcp@b"}
		c     = &cli.KVPair{Key: "tcp@c"}
		peers = &hashPeers{}
		pick  = hashSelector{discovery: peers}.WrapSelect(nil)
		hits  = make(map[string]bool)
	)
	if got := pick(t.Context(), "svc", "Read", 1); got != "" {
		t.Fatal("routed to an empty cluster")
	}
	for i := range 100 {
		peers.peers = []*cli.KVPair{a, b, c}
		before := pick(t.Context(), "svc", "Read", i)
		hits[before] = true
		peers.peers = []*cli.KVPair{c, b, a}
		if got := pick(t.Context(), "svc", "Read", &encodedRequest{hashKey: strconv.Itoa(i)}); got != before {
			t.Fatalf("order changed route from %s to %s", before, got)
		}
		peers.peers = []*cli.KVPair{b, a}
		if got := pick(t.Context(), "svc", "Read", i); got == c.Key || (before != c.Key && got != before) {
			t.Fatalf("unexpected route after removal: %s -> %s", before, got)
		}
	}
	if len(hits) != 3 {
		t.Fatalf("did not use all peers: %v", hits)
	}
}
