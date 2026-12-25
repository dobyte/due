package node_test

import (
	"github.com/dobyte/due/v2/cluster/node"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func ExampleHandle() {
	var (
		proxy     = node.NewNode().Proxy()
		increment = func(_ node.Context, req *wrapperspb.Int64Value, res *wrapperspb.Int64Value) {
			res.Value = req.Value + 1
		}
	)
	proxy.AddRouteHandler(101, node.Handle(increment))
	proxy.AddRouteHandler(102, node.Handle(increment, node.Async, node.NoPool))
	proxy.AddRouteHandler(103, node.Handle(func(ctx node.Context, _ node.NoRequest, res *wrapperspb.Int64Value) {
		res.Value = ctx.UID()
	}))
	proxy.AddRouteHandler(104, node.Handle(func(ctx node.Context, req *wrapperspb.StringValue, _ node.NoResponse) {
		ctx.SetValue("action", req.Value)
	}))
}
