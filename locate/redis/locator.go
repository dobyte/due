package redis

import (
	"context"
	"fmt"
	"sync"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/tls"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/locate"
	"github.com/dobyte/due/v2/log"
	"github.com/redis/go-redis/v9"
)

const (
	userGateKey     = "%s:locate:user:%d:gate"           // string
	userNodeKey     = "%s:locate:user:%d:node"           // hash
	clusterEventKey = "%s:locate:db:%d:cluster:%s:event" // channel
)

const name = "redis"

var _ locate.Locator = &Locator{}

// Locator is a redis locator.
type Locator struct {
	err       error
	opts      *options
	builtin   bool
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	watchers  sync.Map
	receivers sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// NewLocator creates a redis locator.
//
// It initializes the locator and a built-in redis client; when no external client is injected it
// connects to 127.0.0.1:6379 by default.
func NewLocator(opts ...Option) *Locator {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	l := &Locator{}

	defer func() {
		if l.err == nil {
			l.opts = o
			l.ctx, l.cancel = context.WithCancel(o.ctx)
		}
	}()

	if o.client == nil {
		options := &redis.UniversalOptions{
			Addrs:      o.addrs,
			DB:         o.db,
			Username:   o.username,
			Password:   o.password,
			MaxRetries: o.maxRetries,
		}

		if o.certFile != "" && o.keyFile != "" && o.caFile != "" {
			if options.TLSConfig, l.err = tls.MakeRedisTLSConfig(o.certFile, o.keyFile, o.caFile); l.err != nil {
				return l
			}
		}

		o.client, l.builtin = redis.NewUniversalClient(options), true
	}

	return l
}

// Name returns the component name of the locator.
func (l *Locator) Name() string {
	return name
}

// LocateGate locates the gate the user belongs to.
//
// It returns the gate ID of the user and an error when the lookup fails.
func (l *Locator) LocateGate(ctx context.Context, uid int64) (string, error) {
	if l.err != nil {
		return "", l.err
	}

	key := fmt.Sprintf(userGateKey, l.opts.prefix, uid)

	if val, err := l.opts.client.Get(ctx, key).Result(); err != nil && !errors.Is(err, redis.Nil) {
		return "", err
	} else {
		return val, nil
	}
}

// LocateNode locates the node the user belongs to.
//
// It returns the node ID of the user and an error when the lookup fails.
func (l *Locator) LocateNode(ctx context.Context, uid int64, name string) (string, error) {
	if l.err != nil {
		return "", l.err
	}

	key := fmt.Sprintf(userNodeKey, l.opts.prefix, uid)

	if val, err := l.opts.client.HGet(ctx, key, name).Result(); err != nil && !errors.Is(err, redis.Nil) {
		return "", err
	} else {
		return val, nil
	}
}

// LocateNodes locates the nodes the user belongs to.
//
// It returns a mapping from the node names the user is bound to, to their node IDs, and an error
// when the lookup fails.
func (l *Locator) LocateNodes(ctx context.Context, uid int64) (map[string]string, error) {
	if l.err != nil {
		return nil, l.err
	}

	key := fmt.Sprintf(userNodeKey, l.opts.prefix, uid)

	return l.opts.client.HGetAll(ctx, key).Result()
}

// BindGate binds the user to a gate.
//
// It returns an error when binding fails.
func (l *Locator) BindGate(ctx context.Context, uid int64, gid string) error {
	if l.err != nil {
		return l.err
	}

	return l.update(ctx, bindGateScript, userGateKey, &locate.Event{
		UID: uid, Type: locate.BindGate, InsKind: cluster.Gate.String(), InsID: gid,
	}, gid)
}

// BindNode binds the user to a node.
//
// It returns an error when binding fails.
func (l *Locator) BindNode(ctx context.Context, uid int64, name, nid string) error {
	if l.err != nil {
		return l.err
	}

	return l.update(ctx, bindNodeScript, userNodeKey, &locate.Event{
		UID: uid, Type: locate.BindNode, InsKind: cluster.Node.String(), InsID: nid, InsName: name,
	}, name, nid)
}

// UnbindGate unbinds the user from a gate.
//
// It returns an error when unbinding fails.
func (l *Locator) UnbindGate(ctx context.Context, uid int64, gid string) error {
	if l.err != nil {
		return l.err
	}

	return l.update(ctx, unbindGateScript, userGateKey, &locate.Event{
		UID: uid, Type: locate.UnbindGate, InsKind: cluster.Gate.String(), InsID: gid,
	}, gid)
}

// UnbindNode unbinds the user from a node.
//
// It returns an error when unbinding fails.
func (l *Locator) UnbindNode(ctx context.Context, uid int64, name, nid string) error {
	if l.err != nil {
		return l.err
	}

	return l.update(ctx, unbindNodeScript, userNodeKey, &locate.Event{
		UID: uid, Type: locate.UnbindNode, InsKind: cluster.Node.String(), InsID: nid, InsName: name,
	}, name, nid)
}

// Close closes the locator.
//
// It returns an error when closing fails.
func (l *Locator) Close() error {
	if l.err != nil {
		return l.err
	}

	l.closeOnce.Do(func() {
		l.cancel()
		// Join any manager still being installed before waiting for receivers.
		l.mu.Lock()
		l.mu.Unlock()
		l.receivers.Wait()
		l.watchers.Clear()
		if l.builtin {
			l.closeErr = l.opts.client.Close()
		}
	})
	return l.closeErr
}

func (l *Locator) update(ctx context.Context, script *redis.Script, pattern string, evt *locate.Event, values ...any) error {
	msg, err := marshal(evt)
	if err != nil {
		return err
	}
	var (
		key     = fmt.Sprintf(pattern, l.opts.prefix, evt.UID)
		channel = fmt.Sprintf(clusterEventKey, l.opts.prefix, l.opts.db, evt.InsKind)
		args    = append([]any{channel, msg}, values...)
	)
	warning, err := script.Run(ctx, l.opts.client, []string{key}, args...).Text()
	if err != nil {
		return err
	}
	if warning != "" {
		log.Errorf("location event broadcast failed: %s", warning)
	}
	return nil
}

// Watch watches changes of user locations.
//
// It returns a locate watcher and an error when watching fails.
func (l *Locator) Watch(ctx context.Context, kinds ...string) (locate.Watcher, error) {
	if l.err != nil {
		return nil, l.err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(kinds) == 0 {
		return nil, errors.ErrInvalidArgument
	}
	var (
		w     *watcher
		ready <-chan struct{}
		key   = toUniqueKey(kinds...)
	)
	// Install the first consumer before receiving anything. Never hold
	// the locator lock across a dial or a subscription acknowledgement.
	l.mu.Lock()
	if l.ctx.Err() != nil {
		l.mu.Unlock()
		return nil, errors.ErrWatcherStopped
	}
	for {
		value, ok := l.watchers.Load(key)
		if !ok {
			mgr := newWatcherMgr(l, key, kinds...)
			w, ready = mgr.fork()
			l.watchers.Store(key, mgr)
			l.receivers.Go(mgr.watch)
			break
		}
		mgr := value.(*watcherMgr)
		if w, ready = mgr.fork(); w != nil {
			break
		}
		l.watchers.CompareAndDelete(key, mgr)
	}
	l.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, subscribeTimeout)
	defer cancel()
	select {
	case <-ready:
	case <-w.ctx.Done():
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		_ = w.Stop()
		return nil, err
	}
	if w.ctx.Err() != nil {
		_ = w.Stop()
		return nil, errors.ErrWatcherStopped
	}
	if err := w.watcherMgr.initialErr; err != nil {
		_ = w.Stop()
		return nil, err
	}
	return w, nil
}
