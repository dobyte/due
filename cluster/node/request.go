// Author: fuxiao
// Email: 576101059@qq.com
// Date: 2022/6/19 12:20 PM
// Desc: TODO

package node

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/chains"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	taskpool "github.com/dobyte/due/v2/task"
	"github.com/dobyte/due/v2/transport"
	"github.com/jinzhu/copier"
)

// Bound the pool grades used for local messages and private hook snapshots.
const maxPooledPayload = 64 << 10

// request is a request context.
type request struct {
	node      *Node
	ctx       context.Context       // Context
	gid       string                // Source gateway ID
	nid       string                // Source node ID
	pid       string                // Source actor ID
	cid       int64                 // Connection ID
	uid       int64                 // User ID
	seq       int32                 // Message sequence number
	route     int32                 // Message route number
	message   any                   // Message data
	plaintext []byte                // Message plaintext
	plainBuf  *buffer.Bytes         // Owned only by an asynchronous hook snapshot
	cache     []byte                // Serialized message cache, reused across clones to avoid re-serializing
	version   atomic.Int32          // Version number
	routeHook bool                  // Hook or its detached task, never owns the main route
	hookCopy  bool                  // Only detached hook tasks own their snapshot bytes
	chain     *chains.Chain         // Call chain
	actor     atomic.Pointer[Actor] // Current actor
}

// GID returns the gateway ID.
func (r *request) GID() string {
	return r.gid
}

// NID returns the node ID.
func (r *request) NID() string {
	return r.nid
}

// CID returns the connection ID.
func (r *request) CID() int64 {
	return r.cid
}

// UID returns the user ID.
func (r *request) UID() int64 {
	return r.uid
}

// Seq returns the message sequence number.
func (r *request) Seq() int32 {
	return r.seq
}

// Route returns the message route number.
func (r *request) Route() int32 {
	return r.route
}

// Event returns the event type, which is always 0 for a request.
func (r *request) Event() cluster.Event {
	return 0
}

// Kind returns the message kind of the context.
func (r *request) Kind() Kind {
	return Request
}

// Parse parses the message into v.
//
// An empty payload leaves v untouched and reports no error, and the cached plaintext is reused so
// that a repeated parse does not decrypt the message again.
func (r *request) Parse(v any) error {
	if r.plaintext != nil {
		return r.node.opts.codec.Unmarshal(r.plaintext, v)
	}

	var msg []byte

	switch m := r.message.(type) {
	case buffer.Buffer:
		msg = m.Bytes()
	case []byte:
		msg = m
	default:
		return copier.CopyWithOption(v, m, copier.Option{
			DeepCopy: true,
		})
	}

	if len(msg) == 0 {
		return nil
	}

	if r.gid != "" && r.node.opts.encryptor != nil {
		if err := r.decrypt(msg); err != nil {
			return err
		}

		return r.node.opts.codec.Unmarshal(r.plaintext, v)
	}

	return r.node.opts.codec.Unmarshal(msg, v)
}

// decrypt decrypts a message delivered by a gateway and caches the plaintext on the request.
func (r *request) decrypt(msg []byte) error {
	data, err := r.node.opts.encryptor.Decrypt(msg)
	if err != nil {
		return err
	}

	r.plaintext = data

	return nil
}

// Defer adds a deferred call to the defer call chain.
//
// It behaves like the go defer statement but is scoped to the current handler function only, and it
// is recommended over go defer. The difference is that the chain can be cancelled: calling Task or
// Next cancels the chain automatically, and Cancel cancels it manually. bottom reports whether fn is
// attached to the bottom of the chain instead of the top.
func (r *request) Defer(fn func(), bottom ...bool) {
	if r.chain == nil {
		r.chain = chains.NewChain()
	}

	if len(bottom) > 0 && bottom[0] {
		r.chain.AddToTail(fn)
	} else {
		r.chain.AddToHead(fn)
	}
}

// Cancel cancels the defer call chain.
func (r *request) Cancel() {
	if r.chain != nil {
		r.chain.Release()
	}
}

// compareVersionExecDefer fires the head of the defer call chain when the given version is still
// current.
func (r *request) compareVersionExecDefer(version int32) {
	// A task can already be installing its own chain on the same request.
	if r.loadVersion() == version && r.chain != nil {
		r.chain.FireHead()
	}
}

// Clone clones the Context.
func (r *request) Clone() Context {
	return r.clone(false)
}

func (r *request) clone(hook bool) *request {
	c := r.node.reqPool.Get().(*request)
	c.ctx = r.ctx
	c.gid = r.gid
	c.nid = r.nid
	c.cid = r.cid
	c.uid = r.uid
	c.pid = r.pid
	c.seq = r.seq
	c.route = r.route
	c.routeHook = hook
	c.hookCopy = hook
	c.actor.Store(r.actor.Load())

	switch m := r.message.(type) {
	case *buffer.Bytes:
		c.message = clonePayload(m.Bytes(), hook)
	case *buffer.NocopyBuffer:
		c.message = cloneSegments(m, hook)
	case buffer.Buffer:
		message := make([]byte, m.Len())
		offset := 0
		m.VisitBytes(func(bytes []byte) bool {
			offset += copy(message[offset:], bytes)
			return true
		})
		c.message = message
	case []byte:
		c.message = clonePayload(m, hook)
	default:
		// Cache the serialization result on the request so that repeated clones (for example when
		// forwarding a message to multiple actors) serialize only once.
		if r.cache == nil {
			if msg, err := json.Marshal(m); err != nil {
				log.Warnf("marshal request message failed: %v", err)
			} else {
				r.cache = msg
			}
		}

		if r.cache != nil {
			message := make([]byte, len(r.cache))
			copy(message, r.cache)
			c.message = message
		}
	}

	// The plaintext may share its backing array with the message of this request, and the message is
	// released once the request is recycled; copy it to keep the clone independent.
	if hook && len(r.plaintext) > 0 && len(r.plaintext) <= maxPooledPayload {
		c.plainBuf = buffer.MallocBytes(len(r.plaintext))
		c.plaintext = c.plainBuf.Bytes()[:len(r.plaintext):len(r.plaintext)]
		copy(c.plaintext, r.plaintext)
	} else {
		c.plaintext = slices.Clone(r.plaintext)
	}

	return c
}

// Keep the concrete receiver so the visitor and its cursor can stay on the stack.
func cloneSegments(src *buffer.NocopyBuffer, hook bool) any {
	var (
		buf  *buffer.Bytes
		data []byte
		dst  []byte
		size = src.Len()
	)
	if hook && size > 0 && size <= maxPooledPayload {
		buf = buffer.MallocBytes(size)
		data = buf.Bytes()
	} else {
		data = make([]byte, size)
	}
	dst = data
	src.VisitBytes(func(part []byte) bool {
		dst = dst[copy(dst, part):]
		return true
	})
	if buf != nil {
		// Match the zero-filled slice fallback even for a short visit.
		clear(dst)
		return buf
	}
	return data
}

// A hook task always releases its private request. Public clones retain
// their independent byte slices.
func clonePayload(data []byte, hook bool) any {
	if hook && len(data) > 0 && len(data) <= maxPooledPayload {
		buf := buffer.MallocBytes(len(data))
		copy(buf.Bytes(), data)
		return buf
	}
	return slices.Clone(data)
}

// Task submits a task.
//
// It is recommended over taskpool.Add and go func. Calling it cancels every function of the defer
// call chain automatically.
//
// Task must be called at most once per context and must not be combined with Next.
// A route hook borrows the request, so only its task receives a private copy.
func (r *request) Task(fn func(ctx Context)) {
	if !r.node.doAddWait() {
		return
	}

	// Drop the previous stage's callbacks only after the node accepts the task.
	r.releaseDefer()
	if r.routeHook {
		// The router still needs the original request. A hook task must not
		// invoke the post-route hook again when its copy is recycled.
		r = r.clone(true)
	}

	r.submitTask(fn)
}

// requestTask binds a worker entry point once instead of allocating a closure
// per submission. The task pool owns the descriptor until the worker starts.
type requestTask struct {
	run     func()
	req     *request
	fn      func(Context)
	version int32
}

var requestTasks sync.Pool

func (r *request) submitTask(fn func(Context)) {
	task, _ := requestTasks.Get().(*requestTask)
	if task == nil {
		task = new(requestTask)
		task.run = task.execute
	}
	task.req = r
	task.fn = fn
	task.version = r.incrVersion()
	taskpool.Add(task.run)
}

func (task *requestTask) execute() {
	var (
		r       = task.req
		fn      = task.fn
		version = task.version
		node    = r.node
	)
	// Only use locals after Put. Another worker may reuse the descriptor
	// while this callback is blocked or unwinding a panic.
	task.req = nil
	task.fn = nil
	requestTasks.Put(task)

	defer func() {
		r.compareVersionExecDefer(version)
		r.compareVersionRecycle(version)
		node.doDoneWait()
	}()
	fn(r)
}

// Next dispatches the message to the next stage.
//
// Calling it cancels every function of the defer call chain automatically.
func (r *request) Next() error {
	if r.routeHook {
		return errors.ErrIllegalOperation
	}
	return r.node.scheduler.dispatch(r)
}

// Proxy returns the proxy API.
func (r *request) Proxy() *Proxy {
	return r.node.proxy
}

// Context returns the context.
func (r *request) Context() context.Context {
	return r.ctx
}

// SetValue sets a value on the context.
func (r *request) SetValue(key, val any) {
	r.ctx = context.WithValue(r.ctx, key, val)
}

// GetValue returns the value associated with key from the context.
func (r *request) GetValue(key any) any {
	return r.ctx.Value(key)
}

// BindGate binds the gateway.
func (r *request) BindGate(uid ...int64) error {
	switch {
	case len(uid) > 0:
		if err := r.node.proxy.BindGate(r.ctx, r.gid, r.cid, uid[0]); err != nil {
			return err
		}

		r.uid = uid[0]

		return nil
	case r.uid != 0:
		return r.node.proxy.BindGate(r.ctx, r.gid, r.cid, r.uid)
	default:
		return errors.ErrIllegalOperation
	}
}

// UnbindGate unbinds the gateway.
func (r *request) UnbindGate(uid ...int64) error {
	switch {
	case len(uid) > 0:
		return r.node.proxy.UnbindGate(r.ctx, uid[0])
	case r.uid != 0:
		return r.node.proxy.UnbindGate(r.ctx, r.uid)
	default:
		return errors.ErrIllegalOperation
	}
}

// BindNode binds the node.
func (r *request) BindNode(uid ...int64) error {
	switch {
	case len(uid) > 0:
		return r.node.proxy.BindNode(r.ctx, uid[0])
	case r.uid != 0:
		return r.node.proxy.BindNode(r.ctx, r.uid)
	default:
		return errors.ErrIllegalOperation
	}
}

// UnbindNode unbinds the node.
func (r *request) UnbindNode(uid ...int64) error {
	switch {
	case len(uid) > 0:
		return r.node.proxy.UnbindNode(r.ctx, uid[0])
	case r.uid != 0:
		return r.node.proxy.UnbindNode(r.ctx, r.uid)
	default:
		return errors.ErrIllegalOperation
	}
}

// Subscribe subscribes to a channel.
func (r *request) Subscribe(channel string, uids ...int64) error {
	if len(uids) > 0 {
		return r.node.proxy.Subscribe(r.ctx, &cluster.SubscribeArgs{
			Kind:    cluster.User,
			Targets: uids,
			Channel: channel,
		})
	} else {
		if r.gid == "" {
			return errors.ErrIllegalOperation
		}

		return r.node.proxy.Subscribe(r.ctx, &cluster.SubscribeArgs{
			GID:     r.gid,
			Kind:    cluster.Conn,
			Targets: []int64{r.cid},
			Channel: channel,
		})
	}
}

// Unsubscribe unsubscribes from a channel.
func (r *request) Unsubscribe(channel string, uids ...int64) error {
	if len(uids) > 0 {
		return r.node.proxy.Unsubscribe(r.ctx, &cluster.UnsubscribeArgs{
			Kind:    cluster.User,
			Targets: uids,
			Channel: channel,
		})
	} else {
		if r.gid == "" {
			return errors.ErrIllegalOperation
		}

		return r.node.proxy.Unsubscribe(r.ctx, &cluster.UnsubscribeArgs{
			GID:     r.gid,
			Kind:    cluster.Conn,
			Targets: []int64{r.cid},
			Channel: channel,
		})
	}
}

// BindActor binds an actor.
func (r *request) BindActor(kind, id string) error {
	return r.node.scheduler.bindActor(r.uid, kind, id)
}

// UnbindActor unbinds an actor.
func (r *request) UnbindActor(kind string) {
	r.node.scheduler.unbindActor(r.uid, kind)
}

// Spawn creates a new actor.
func (r *request) Spawn(creator Creator, opts ...ActorOption) (*Actor, error) {
	return r.node.scheduler.spawn(creator, opts...)
}

// Kill kills an existing actor.
func (r *request) Kill(kind, id string) bool {
	return r.node.scheduler.kill(kind, id)
}

// Actor returns an actor.
func (r *request) Actor(kind, id string) (*Actor, bool) {
	return r.node.scheduler.load(kind, id)
}

// Invoke calls a function in a thread-safe way.
//
// In a global handler the context delegates to [Proxy.Invoke], and in an actor handler it delegates
// to [Actor.Invoke]. isBlock reports whether the call blocks; it does not block by default.
func (r *request) Invoke(fn func(), isBlock ...bool) error {
	if actor := r.actor.Load(); actor != nil {
		return actor.Invoke(fn, isBlock...)
	} else {
		return r.node.proxy.Invoke(fn, isBlock...)
	}
}

// AfterFunc schedules a delayed call and is used the same way as [time.AfterFunc].
//
// In a global handler the context delegates to [Proxy.AfterFunc], and in an actor handler it
// delegates to [Actor.AfterFunc].
func (r *request) AfterFunc(d time.Duration, f func()) (*Timer, error) {
	if actor := r.actor.Load(); actor != nil {
		return actor.AfterFunc(d, f)
	} else {
		return r.node.proxy.AfterFunc(d, f)
	}
}

// AfterInvoke schedules a thread-safe delayed call.
//
// In a global handler the context delegates to [Proxy.AfterInvoke], and in an actor handler it
// delegates to [Actor.AfterInvoke].
func (r *request) AfterInvoke(d time.Duration, f func()) (*Timer, error) {
	if actor := r.actor.Load(); actor != nil {
		return actor.AfterInvoke(d, f)
	} else {
		return r.node.proxy.AfterInvoke(d, f)
	}
}

// GetIP returns the client IP.
func (r *request) GetIP() (string, error) {
	if r.gid == "" {
		return "", errors.ErrIllegalOperation
	}

	return r.node.proxy.GetIP(r.ctx, &cluster.GetIPArgs{
		GID:    r.gid,
		Kind:   cluster.Conn,
		Target: r.cid,
	})
}

// Deliver delivers a message to a node for handling.
func (r *request) Deliver(args *cluster.DeliverArgs) error {
	return r.node.proxy.Deliver(r.ctx, args)
}

// Reply replies with a message.
func (r *request) Reply(message *cluster.Message) error {
	switch {
	case r.gid != "": // From a gateway
		return r.replyGate(message)
	case r.pid != "": // From an actor
		return r.replyActor(message)
	case r.nid != "": // From another node
		if r.nid == r.node.opts.id {
			return nil
		}

		return r.node.proxy.Deliver(r.ctx, &cluster.DeliverArgs{
			NID:     r.nid,
			UID:     r.uid,
			Message: message,
		})
	default:
		return errors.ErrIllegalOperation
	}
}

func (r *request) replyGate(message *cluster.Message) error {
	return r.node.proxy.Push(r.ctx, &cluster.PushArgs{
		GID:     r.gid,
		Kind:    cluster.Conn,
		Target:  r.cid,
		Message: message,
	})
}

func (r *request) replyActor(message *cluster.Message) error {
	if actor, ok := r.node.scheduler.doLoad(r.pid); ok {
		return actor.Deliver(r.uid, message)
	}
	return nil
}

// Response responds with a message.
func (r *request) Response(message any) error {
	// Keep gateway and actor envelopes on the stack, separate from remote delivery.
	if r.gid != "" {
		return r.replyGate(&cluster.Message{Route: r.route, Seq: r.seq, Data: message})
	}
	if r.pid != "" {
		return r.replyActor(&cluster.Message{Route: r.route, Seq: r.seq, Data: message})
	}
	return r.Reply(&cluster.Message{
		Route: r.route,
		Seq:   r.seq,
		Data:  message,
	})
}

// Disconnect closes the connection that comes from a gateway.
func (r *request) Disconnect(force ...bool) error {
	if r.gid == "" {
		return errors.ErrIllegalOperation
	}

	return r.node.proxy.Disconnect(r.ctx, &cluster.DisconnectArgs{
		GID:    r.gid,
		Kind:   cluster.Conn,
		Target: r.cid,
		Force:  len(force) > 0 && force[0],
	})
}

// NewMeshClient creates a new microservice client.
//
// target supports three modes:
//
//	service direct mode:    direct://127.0.0.1:8011
//	service direct mode:    direct://711baf8d-8a06-11ef-b7df-f4f19e1f0070
//	service discovery mode: discovery://service_name
func (r *request) NewMeshClient(target string) (transport.Client, error) {
	return r.node.proxy.NewMeshClient(target)
}

// storeActor stores the current actor.
func (r *request) storeActor(actor *Actor) {
	r.actor.Store(actor)
}

// deleteActor clears the current actor.
func (r *request) deleteActor() {
	r.actor.Store(nil)
}

// incrVersion increments the version number.
func (r *request) incrVersion() int32 {
	return r.version.Add(1)
}

// decrVersion decrements the version number.
func (r *request) decrVersion() int32 {
	return r.version.Add(-1)
}

// loadVersion returns the version number.
func (r *request) loadVersion() int32 {
	return r.version.Load()
}

// cancelDefer cancels the defer call chain.
func (r *request) cancelDefer() {
	if r.chain != nil {
		r.chain.Cancel()
	}
}

// recoverDefer recovers the defer call chain.
func (r *request) recoverDefer() {
	if r.chain != nil {
		r.chain.Recover()
	}
}

// releaseDefer releases the defer call chain.
func (r *request) releaseDefer() {
	if r.chain != nil {
		r.chain.Release()
	}
}

// compareVersionRecycle recycles the request object after comparing the version number.
func (r *request) compareVersionRecycle(version int32) {
	// A task may finish and return r to the pool before its caller unwinds.
	// Advance the version so an old stage cannot match the next request.
	if r.version.CompareAndSwap(version, version+1) {
		if !r.routeHook && r.node.router.postRouteHandler != nil {
			r.routeHook = true
			safeCallContextHandler(r.node.router.postRouteHandler, r)
		}

		r.release()
	}
}

// release releases the request object.
//
// Keep the version across pool cycles. The chain object is retained for reuse.
func (r *request) release() {
	if r.plainBuf != nil {
		clear(r.plainBuf.Bytes())
		r.plainBuf.Release()
		r.plainBuf = nil
	}
	if b, ok := r.message.(buffer.Buffer); ok {
		// In-place decryption may also have left plaintext in the snapshot body.
		if r.hookCopy && r.plaintext != nil {
			clear(b.Bytes())
		}
		b.Release()
	}

	r.ctx = context.Background()
	r.gid = ""
	r.cid = 0
	r.uid = 0
	r.pid = ""
	r.nid = ""
	r.seq = 0
	r.route = 0
	r.routeHook = false
	r.hookCopy = false
	r.message = nil
	r.plaintext = nil
	r.cache = nil
	r.actor.Store(nil)

	if r.chain != nil {
		r.chain.Release()
	}

	r.node.reqPool.Put(r)
}
