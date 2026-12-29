package driver

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dobyte/due/v2/core/value"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/utils/xconv"
	"github.com/dobyte/due/v2/utils/xreflect"
)

// Preserve the original wire format, including an explicitly empty payload.
type envelope struct {
	ID        string  `json:"id"`
	Topic     string  `json:"topic"`
	Payload   *string `json:"payload"`
	Timestamp int64   `json:"timestamp"`
}

// Mode distinguishes best-effort broadcasts from the two group handler contracts.
type Mode uint8

const (
	Broadcast Mode = iota
	Balanced
	Reliable
)

// LegacyMode interprets the existing optional balance argument.
func LegacyMode(balance []bool) Mode {
	if len(balance) > 0 && balance[0] {
		return Balanced
	}
	return Broadcast
}

// Keep the legacy scalar representation. Composite values must never
// fall back to fmt formatting, which bypasses JSON field exclusions.
func encodePayload(payload any) (string, error) {
	switch payload.(type) {
	case []byte, *[]byte, time.Time, *time.Time:
		return xconv.String(payload), nil
	}
	kind, _ := xreflect.Value(payload)
	switch kind {
	case reflect.Invalid, reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return xconv.String(payload), nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Encode serializes the existing Due event format.
func Encode(topic, id string, payload any, now time.Time) ([]byte, error) {
	if id == "" || topic == "" || !utf8.ValidString(id) || !utf8.ValidString(topic) {
		return nil, errors.ErrInvalidArgument
	}
	data, err := encodePayload(payload)
	if err != nil {
		return nil, err
	}
	if !utf8.ValidString(data) {
		return nil, errors.ErrInvalidArgument
	}
	return json.Marshal(&envelope{ID: id, Topic: topic, Payload: &data, Timestamp: now.UnixNano()})
}

// Decode rejects incomplete envelopes before they reach a handler.
func Decode(raw []byte) (*eventbus.Event, error) {
	if !utf8.Valid(raw) {
		return nil, errors.ErrInvalidMessage
	}
	var e envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	return e.event()
}

// DecodeString accepts a wire envelope already held as text by the backend.
func DecodeString(raw string) (*eventbus.Event, error) {
	if !utf8.ValidString(raw) {
		return nil, errors.ErrInvalidMessage
	}
	var e envelope
	if err := json.UnmarshalString(raw, &e); err != nil {
		return nil, err
	}
	return e.event()
}

func (e *envelope) event() (*eventbus.Event, error) {
	if e.ID == "" || e.Topic == "" || e.Timestamp == 0 || e.Payload == nil {
		return nil, errors.ErrInvalidMessage
	}
	return &eventbus.Event{ID: e.ID, Topic: e.Topic, Timestamp: time.Unix(0, e.Timestamp), Payload: value.NewValue(*e.Payload)}, nil
}

// Adapt treats normal return as successful completion of a legacy handler.
func Adapt(fn eventbus.EventHandler) eventbus.ReliableEventHandler {
	return func(_ context.Context, e *eventbus.Event) error { fn(e); return nil }
}

// Invoke isolates both panics and edits to the delivered event.
func Invoke(ctx context.Context, fn eventbus.ReliableEventHandler, event *eventbus.Event) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if v := recover(); v != nil {
			err = errors.New(fmt.Sprintf("event handler panic: %v", v))
			log.Errorf("event handler failed, topic=%s id=%s: %v", event.Topic, event.ID, err)
		}
	}()
	copyEvent := *event
	// Value.Bytes exposes a zero-copy view of the underlying string.
	if event.Payload != nil {
		if s, ok := event.Payload.Value().(string); ok {
			copyEvent.Payload = value.NewValue(strings.Clone(s))
		}
	}
	return fn(ctx, &copyEvent)
}

// StartDelivery keeps a single delivery in flight per reader. The buffered result
// allows a callback to unsubscribe or close its own bus without waiting on
// itself. If canceled, the caller must leave the delivery unacknowledged.
func StartDelivery(ctx context.Context, fn eventbus.ReliableEventHandler, event *eventbus.Event, attempts int) <-chan error {
	done := make(chan error, 1)
	go func() {
		// Goexit runs defers but cannot be recovered. Always release the
		// reader and report an interrupted callback as a failed delivery.
		var (
			err       error
			completed bool
		)
		defer func() {
			if !completed {
				err = errors.New("event handler exited without returning")
			}
			done <- err
		}()
		err = invokeAttempts(ctx, fn, event, attempts)
		completed = true
	}()
	return done
}

// Deliver waits for a handler or cancellation of the consumer.
func Deliver(ctx context.Context, fn eventbus.ReliableEventHandler, event *eventbus.Event, attempts int) error {
	done := StartDelivery(ctx, fn, event, attempts)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// Wait reports whether the delay elapsed before cancellation.
func Wait(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

func invokeAttempts(ctx context.Context, fn eventbus.ReliableEventHandler, event *eventbus.Event, attempts int) error {
	var err error
	for i := range attempts {
		if i > 0 && !Wait(ctx, time.Duration(i)*100*time.Millisecond) {
			err = ctx.Err()
			break
		}
		err = Invoke(ctx, fn, event)
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	return err
}
