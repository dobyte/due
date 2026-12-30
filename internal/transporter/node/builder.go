package node

import "github.com/dobyte/due/v2/internal/transporter/internal/drpc"

type ClientOptions = drpc.ClientOptions

type Builder = drpc.Builder[Client]

func NewBuilder(opts *ClientOptions) *Builder {
	return drpc.NewBuilder(opts, NewClient)
}
