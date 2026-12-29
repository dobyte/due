package packetbuf

import (
	"math/bits"
	"reflect"

	"github.com/dobyte/due/v2/packet"
)

// The default packer type is private. A custom packer can implement the same
// optional interfaces while relying on the original buffer layout.
var defaultPackerType = reflect.TypeOf(packet.NewPacker).Out(0)

// UsesDefaultPacker reports whether the built-in packet layout is in use.
func UsesDefaultPacker() bool {
	return reflect.TypeOf(packet.GetPacker()) == defaultPackerType
}

// DeliverHeadroom restores the transport space normally reserved by packet.Read
// when a gate rebuilds a decrypted message. Keep the original power-of-two
// buffer grade, even if that means using a separate transport header.
func DeliverHeadroom(size int) int {
	var (
		header = packet.MessageBufferHeadroom()
		extra  = packet.ReadBufferHeadroom()
		total  = uint(size) + uint(header)
	)
	if UsesDefaultPacker() && bits.Len(total-1) == bits.Len(total+uint(extra)-1) {
		return header + extra
	}
	return header
}
