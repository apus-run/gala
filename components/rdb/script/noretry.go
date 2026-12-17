package script

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/redis/go-redis/v9"
)

// ErrNoScript means the command or a hook reported NOSCRIPT after dispatch.
// Use [errors.Is] for diagnostics only. The write may already have committed.
var ErrNoScript = errors.New("script: NOSCRIPT reported after dispatch (execution outcome unknown)")

var errNilHook = errors.New("script: Redis hook returned a typed nil error")

// NoRetry sends each Eval or EvalSha without replay. EvalRO, EvalShaRO,
// ScriptLoad and ScriptExists keep the client's retry policy. Errors from
// hooks cannot establish which command failed.
//
// Use [redis.Script.Eval] to send source directly, or preload before EvalSha.
// A cold EvalSha returns [ErrNoScript] without triggering [redis.Script.Run]'s
// EVAL fallback. A lost reply or a hook failure leaves the outcome unknown.
//
// Use a native go-redis Client, Ring, Conn or Tx. For ClusterClient use
// MaxRedirects: -1 (MaxRetries: -1 for Sentinel's FailoverClusterClient).
// Give each client its own options and leave them unchanged after construction.
// All hooks must return a literal nil on success and valid errors on failure.
// Never return or wrap a typed nil, or retry the command in a hook.
// NoRetry can check only errors that reach it. go-redis may inspect errors
// from connection setup, cluster nodes and ring shards before returning.
// Unsupported clients, including wrappers and pipelines, return
// [errors.ErrUnsupported] without sending or queuing commands.
func NoRetry(c redis.Scripter) redis.Scripter {
	switch c.(type) {
	case oneShot:
		return c
	case *redis.Client, *redis.Ring, *redis.Conn, *redis.Tx, *redis.ClusterClient:
		if d, ok := c.(dispatcher); ok && !isNil(d) {
			return oneShot{d}
		}
	}
	return oneShot{}
}

type dispatcher interface {
	redis.Scripter
	Pipeline() redis.Pipeliner
	Process(context.Context, redis.Cmder) error
}

type oneShot struct{ client dispatcher }

// Check every call, including ScriptLoad before server-side SHA execution.
// Reusing ClusterOptions in a second constructor can re-enable redirects
// on the first client. go-redis handles those before checking Cmder.NoRetry.
func (c oneShot) supported() bool {
	if cluster, ok := c.client.(*redis.ClusterClient); ok {
		opt := cluster.Options()
		return opt != nil && opt.MaxRedirects == 0
	}
	return c.client != nil
}

// A fresh pipeline builds the native command with its argument encoding and
// key position. We never call Exec. Only Process sends the command.
func (c oneShot) Eval(ctx context.Context, src string, keys []string, args ...any) *redis.Cmd {
	if !c.supported() {
		return redis.NewCmdResult(nil, errors.ErrUnsupported)
	}
	return c.send(ctx, c.client.Pipeline().Eval(ctx, src, keys, args...))
}

func (c oneShot) EvalSha(ctx context.Context, hash string, keys []string, args ...any) *redis.Cmd {
	if !c.supported() {
		return redis.NewCmdResult(nil, errors.ErrUnsupported)
	}
	return c.send(ctx, c.client.Pipeline().EvalSha(ctx, hash, keys, args...))
}

type oneShotCmd struct{ *redis.Cmd }

func (*oneShotCmd) NoRetry() bool { return true }
func (c *oneShotCmd) Clone() redis.Cmder {
	return &oneShotCmd{c.Cmd.Clone().(*redis.Cmd)}
}

func (c oneShot) send(ctx context.Context, cmd *redis.Cmd) *redis.Cmd {
	var wire redis.Cmder = cmd
	switch cmd.Name() {
	case "eval", "evalsha":
		wire = &oneShotCmd{cmd}
	}
	// Process stores the hook chain's final error on the command.
	_ = c.client.Process(ctx, wire)
	checkReply(wire)
	return cmd
}

// Reads retain the native retry policy and their original valid errors.
func checkReply(cmd redis.Cmder) {
	err := cmd.Err()
	if err == nil || err == redis.Nil {
		return
	}
	write := cmd.NoRetry()
	if filtered, invalid := executionError(err, write); filtered != nil && (write || invalid) {
		cmd.SetErr(filtered)
	}
}

// Only the filtered children participate in traversal. Is and As match the
// current wrapper so a hook's business or network error keeps its identity.
type scriptFailure struct {
	error
	causes []error
}

// %w and Join can retain the driver's retry advice in the outer text.
// Change only the diagnostic. Classification never depends on this text.
func (e *scriptFailure) Error() string {
	return strings.ReplaceAll(e.error.Error(), redis.ErrNoScript.Error(), ErrNoScript.Error())
}

func (e *scriptFailure) Unwrap() []error { return e.causes }

func (e *scriptFailure) Is(target error) bool {
	if reflect.ValueOf(e.error).Comparable() && e.error == target {
		return true
	}
	m, ok := e.error.(interface{ Is(error) bool })
	return ok && m.Is(target)
}

func (e *scriptFailure) As(target any) bool {
	// errors.As validates target. Assign this node without searching its
	// original children, which may still contain a cache-miss reply.
	src, dst := reflect.ValueOf(e.error), reflect.ValueOf(target).Elem()
	if src.Type().AssignableTo(dst.Type()) {
		dst.Set(src)
		return true
	}
	m, ok := e.error.(interface{ As(any) bool })
	return ok && m.As(target)
}

type timeout interface{ Timeout() bool }

// Only a node that originally reported Timeout should expose that method.
type timedFailure struct {
	*scriptFailure
	timeout
}

// executionError visits each branch once. A nil replacement means unchanged.
// A typed nil makes even the original wrapper's Error method unsafe.
func executionError(err error, write bool) (replacement error, invalid bool) {
	if isNil(err) {
		return errNilHook, true
	}
	if err == redis.ErrNoScript {
		return ErrNoScript, false
	}
	var children []error
	switch e := err.(type) {
	case *scriptFailure, *timedFailure:
		return nil, false
	case interface{ Unwrap() error }:
		if child := e.Unwrap(); child != nil {
			children = []error{child}
		}
	case interface{ Unwrap() []error }:
		children = e.Unwrap()
	}

	// Only wrappers with filtered children need a new view of the tree.
	var filtered []error
	for i, child := range children {
		next, bad := executionError(child, write)
		if next == nil {
			continue
		}
		if filtered == nil {
			filtered = slices.Clone(children)
		}
		filtered[i] = next
		invalid = invalid || bad
	}
	if invalid || !write {
		// Keep safe siblings of a typed nil. A valid read always keeps its
		// original error, even when it contains a cache-miss reply.
		return errors.Join(filtered...), invalid
	}

	// Probe only the current node. Calling errors.Is or errors.As on the
	// original error could unwrap it again, even if it returned no children.
	node := &scriptFailure{error: err}
	if node.Is(redis.ErrNoScript) || redis.HasErrorPrefix(node, "NOSCRIPT") {
		node.error = errors.New(err.Error())
		if len(children) == 0 {
			return node.error, false
		}
		if filtered == nil {
			filtered = slices.Clone(children)
		}
	}
	if filtered == nil {
		return nil, false
	}
	node.causes = filtered
	if t, ok := err.(timeout); ok {
		return &timedFailure{node, t}, false
	}
	return node, false
}

func (c oneShot) EvalRO(ctx context.Context, src string, keys []string, args ...any) *redis.Cmd {
	if !c.supported() {
		return redis.NewCmdResult(nil, errors.ErrUnsupported)
	}
	return c.send(ctx, c.client.Pipeline().EvalRO(ctx, src, keys, args...))
}

func (c oneShot) EvalShaRO(ctx context.Context, hash string, keys []string, args ...any) *redis.Cmd {
	if !c.supported() {
		return redis.NewCmdResult(nil, errors.ErrUnsupported)
	}
	return c.send(ctx, c.client.Pipeline().EvalShaRO(ctx, hash, keys, args...))
}

func (c oneShot) ScriptLoad(ctx context.Context, src string) *redis.StringCmd {
	if !c.supported() {
		return redis.NewStringResult("", errors.ErrUnsupported)
	}
	cmd := c.client.ScriptLoad(ctx, src)
	checkReply(cmd)
	return cmd
}

func (c oneShot) ScriptExists(ctx context.Context, hashes ...string) *redis.BoolSliceCmd {
	if !c.supported() {
		return redis.NewBoolSliceResult(nil, errors.ErrUnsupported)
	}
	cmd := c.client.ScriptExists(ctx, hashes...)
	checkReply(cmd)
	return cmd
}
