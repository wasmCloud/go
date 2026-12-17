package main

// The forwarding layer: how a labeled kv import becomes something the HTTP
// handlers can use without caring which server it reaches.
//
// componentize-go generates one Go package per `(implements ..)` label, here
// imports/east and imports/west (committed, refreshed by
// ../regenerate_bindings.sh). Those packages are the only thing that can
// carry the labeled `//go:wasmimport east [method]bucket.get` directive,
// because //go:wasmimport takes its instance name as a compile-time literal.
// That is why `go.wasmcloud.dev/component/nats` cannot reach a labeled
// binding on its own: its committed bindings name the plain instance. For
// core pub/sub the SDK offers a hook (`nats.Core` / `nats.NewConn`); for KV a
// `bucket` resource belongs to the instance it was generated for, so this
// file is that hook.
//
// Both generated packages declare their own `Bucket`, `Entry`, `KeyPage` and
// `BucketStatus`, so `east.Entry` and `west.Entry` are different Go types.
// They are generated from the same WIT, though, so their underlying struct
// types are identical. The generic adapter below relies on that: it accepts
// any label's package and converts its records to the SDK's `nats.Entry` and
// friends. Adding a third server is one more line in `stores`.

import (
	"fmt"
	"time"

	witTypes "go.bytecodealliance.org/pkg/wit/types"
	kv "go.wasmcloud.dev/component/imports/wasmcloud_nats_0_1_4_kv"
	types "go.wasmcloud.dev/component/imports/wasmcloud_nats_0_1_4_types"
	"go.wasmcloud.dev/component/nats"

	"github.com/wasmCloud/go/examples/components/nats-kv-two-servers/imports/east"
	"github.com/wasmCloud/go/examples/components/nats-kv-two-servers/imports/west"
)

// stores maps the label (as it appears in the URL) to the binding it reaches.
// The keys are the same strings as the WIT labels, the host group `bindings:`
// keys and the manifest's `hostInterfaces[].name`, which keeps the URL honest
// about which connection a request uses.
var stores = map[string]store{
	"east": newStore[*east.Bucket, east.Entry, east.KeyPage, east.BucketStatus]("east", east.Open),
	"west": newStore[*west.Bucket, west.Entry, west.KeyPage, west.BucketStatus]("west", west.Open),
}

// Bucket is the slice of the kv `bucket` resource this example uses, in the
// SDK's Go types.
type Bucket interface {
	Get(key string) (nats.Entry, error)
	Put(key string, value []byte) (uint64, error)
	Delete(key string) error
	Keys(filter string) (nats.KeyPage, error)
	Status() (nats.BucketStatus, error)
	Close()
}

// store is one binding: a label and a way to open a bucket through it.
type store struct {
	label string
	open  func(bucket string) (Bucket, error)
}

// The shapes wit-bindgen gives `entry`, `key-page` and `bucket-status` in
// every labeled package. Unnamed struct types, so a labeled package's named
// type converts to them.
type (
	witEntry = struct {
		Key                string
		Value              []uint8
		Revision           uint64
		CreatedAtUnixNanos uint64
		Operation          uint8
	}
	witKeyPage = struct {
		Keys      []string
		Truncated bool
	}
	witStatus = struct {
		Bucket     string
		Values     uint64
		History    uint8
		TtlSeconds uint64
		Bytes      uint64
	}
)

// genBucket is the method set every generated `*Bucket` has, whatever its
// label.
type genBucket[E ~witEntry, K ~witKeyPage, S ~witStatus] interface {
	Get(key string) witTypes.Result[E, types.NatsError]
	Put(key string, value []uint8) witTypes.Result[uint64, types.NatsError]
	Delete(key string) witTypes.Result[witTypes.Unit, types.NatsError]
	Keys(filter string) witTypes.Result[K, types.NatsError]
	Status() witTypes.Result[S, types.NatsError]
	Drop()
}

func newStore[B genBucket[E, K, S], E ~witEntry, K ~witKeyPage, S ~witStatus](
	label string,
	open func(bucket string) witTypes.Result[B, types.NatsError],
) store {
	return store{
		label: label,
		open: func(bucket string) (Bucket, error) {
			res := open(bucket)
			if res.IsErr() {
				return nil, convertError(res.Err())
			}
			return labeledBucket[B, E, K, S]{inner: res.Ok()}, nil
		},
	}
}

// labeledBucket adapts one generated `*Bucket` to Bucket.
type labeledBucket[B genBucket[E, K, S], E ~witEntry, K ~witKeyPage, S ~witStatus] struct {
	inner B
}

func (b labeledBucket[B, E, K, S]) Get(key string) (nats.Entry, error) {
	res := b.inner.Get(key)
	if res.IsErr() {
		return nats.Entry{}, convertError(res.Err())
	}
	// A labeled entry converts to the SDK's own generated kv.Entry, which
	// the SDK knows how to turn into a nats.Entry.
	return nats.FromWitEntry(kv.Entry(res.Ok())), nil
}

func (b labeledBucket[B, E, K, S]) Put(key string, value []byte) (uint64, error) {
	res := b.inner.Put(key, value)
	if res.IsErr() {
		return 0, convertError(res.Err())
	}
	return res.Ok(), nil
}

func (b labeledBucket[B, E, K, S]) Delete(key string) error {
	res := b.inner.Delete(key)
	if res.IsErr() {
		return convertError(res.Err())
	}
	return nil
}

func (b labeledBucket[B, E, K, S]) Keys(filter string) (nats.KeyPage, error) {
	res := b.inner.Keys(filter)
	if res.IsErr() {
		return nats.KeyPage{}, convertError(res.Err())
	}
	p := witKeyPage(res.Ok())
	return nats.KeyPage{Keys: p.Keys, Truncated: p.Truncated}, nil
}

func (b labeledBucket[B, E, K, S]) Status() (nats.BucketStatus, error) {
	res := b.inner.Status()
	if res.IsErr() {
		return nats.BucketStatus{}, convertError(res.Err())
	}
	s := witStatus(res.Ok())
	return nats.BucketStatus{
		Bucket:  s.Bucket,
		Values:  s.Values,
		History: s.History,
		TTL:     time.Duration(s.TtlSeconds) * time.Second,
		Bytes:   s.Bytes,
	}, nil
}

func (b labeledBucket[B, E, K, S]) Close() { b.inner.Drop() }

// convertError maps a nats-error onto the SDK's Go errors, so errors.Is /
// errors.As work the same as with the SDK's own helpers. It mirrors the SDK's
// unexported convertError for the cases KV can return. `nats-error` comes
// from the unlabeled types interface, so this one function serves every
// label.
func convertError(e types.NatsError) error {
	switch e.Tag() {
	case types.NatsError_KeyNotFound:
		return nats.ErrKeyNotFound
	case types.NatsError_Denied:
		d := e.Denied()
		return &nats.DeniedError{
			Reason: nats.DenialReason(d.Reason),
			Target: nats.DeniedTarget(d.Target.Tag()),
			Name:   d.Name,
		}
	case types.NatsError_NotFound:
		return &nats.NotFoundError{Resource: e.NotFound()}
	case types.NatsError_RevisionMismatch:
		return &nats.RevisionMismatchError{Current: e.RevisionMismatch()}
	case types.NatsError_MaxPayloadExceeded:
		return &nats.MaxPayloadExceededError{Limit: e.MaxPayloadExceeded()}
	case types.NatsError_LimitExceeded:
		return &nats.LimitExceededError{Detail: e.LimitExceeded()}
	case types.NatsError_UnsupportedByServer:
		return &nats.UnsupportedByServerError{Detail: e.UnsupportedByServer()}
	case types.NatsError_Disconnected:
		return nats.ErrDisconnected
	case types.NatsError_Connection:
		return fmt.Errorf("nats: connection: %s", e.Connection())
	case types.NatsError_Timeout:
		return fmt.Errorf("nats: timeout: %s", e.Timeout())
	case types.NatsError_Jetstream:
		return fmt.Errorf("nats: jetstream: %s", e.Jetstream())
	case types.NatsError_Unexpected:
		return fmt.Errorf("nats: %s", e.Unexpected())
	default:
		return fmt.Errorf("nats: error (tag %d)", e.Tag())
	}
}
