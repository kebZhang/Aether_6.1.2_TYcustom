// SPDX-License-Identifier: Apache-2.0

// Package grpclog [logON 1203] writes the pfcpiface side of the rule
// programming into bessd to /tmp/UPF_grpc_log.txt (override:
// UPF_GRPC_LOG_PATH), so that the time a PFCP request spends in
// SendMsgToUPF (PFCP_log fp_start..fp_done) can be split into the Go side
// (rule goroutines, gRPC client) and bessd (Modify_PLAN/Debug_UPF_plan_1203.md).
//
// Same design as internal/pfcplog: the hot path takes clock readings, copies a
// fixed-size Record onto a buffered channel and never blocks (a full queue
// drops the record and counts it); one writer goroutine formats the lines and
// owns the file. Stamps are UnixNano, written as RFC3339Nano UTC.
//
// Line kinds:
//
//	kind "batch"  one per SendMsgToUPFWithCompletion call that has rules
//	              (written on the reader goroutine): batch_id, method
//	              (add|mod|del|clear), calls (rule goroutines started),
//	              batch_start (before the first rule goroutine), join_done
//	              (GRPCJoin returned), completed (false = hit the 1 s timeout),
//	              succeeded.
//	kind "rpc"    one per gRPC call to bessd (client interceptor, written on
//	              the calling goroutine): rpc_id (also sent to bessd as gRPC
//	              metadata x-ty-rpc-id; bessd writes it in BESSD_rpc_log),
//	              batch_id (0 = not part of a batch), g_id / g_seq / g_start
//	              (the rule goroutine that made the call, the call's 1-based
//	              position in it -- a QER goroutine makes its uplink and
//	              downlink calls one after the other -- and when that goroutine
//	              started; 0/""  when not made by a rule goroutine), method
//	              (gRPC method, last path segment), name / cmd (bessd module
//	              and command of a ModuleCommand), call_start, call_end,
//	              grpc_code.
//	kind "wire"   [logON 1204] one per gRPC call to bessd (wire.go, written
//	              by the writer goroutine): rpc_id, conn_id / stream_id (the
//	              TCP connection and HTTP/2 stream of the call), req_arrive
//	              (the Write that put the last byte of the request into the
//	              connection returned), rsp_arrive (the read that took the
//	              last byte of the response off the connection returned),
//	              rsp_end (trailers | data | rst | cancel: how the stream
//	              ended; cancel = pfcpiface reset it, no rsp_arrive).
//	event "dropped" the number of records lost to a full queue so far,
//	              written when it changes.
//	event "hpack_error" [logON 1204] the request headers of conn_id could not
//	              be decoded (e.g. a dropped record); no more wire lines for it.
//
// A zero stamp is written as "".
package grpclog

import (
	"bufio"
	"context"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/omec-project/upf-epc/internal/accesslog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// srcNF is the NF this binary runs as.
const srcNF = "UPF"

// Enabled is this NF's log switch, accesslog.Enabled (internal/accesslog/switch.go).
const Enabled = accesslog.Enabled

// RPCIDKey is the gRPC metadata key that carries rpc_id to bessd.
const RPCIDKey = "x-ty-rpc-id"

const (
	queueCapacity    = 1 << 13
	writerBufferSize = 1 << 18
	flushInterval    = 200 * time.Millisecond
	flushWait        = 2 * time.Second

	envPath     = "UPF_GRPC_LOG_PATH"
	defaultPath = "/tmp/UPF_grpc_log.txt"
)

// Kind is the kind of line.
type Kind uint8

const (
	KindBatch Kind = iota + 1
	KindRPC
	KindWire // [logON 1204] wire.go
)

// Record is one line. Times are UnixNano, 0 = not reached. Copying it does not
// allocate (the strings are copied as headers).
type Record struct {
	Kind      Kind
	Completed bool // batch
	Succeeded bool // batch
	GSeq      uint8
	Calls     int32
	Code      uint32 // rpc: gRPC status code
	BatchID   uint64
	RPCID     uint64
	GID       uint64
	Method    string // batch: add|mod|del|clear; rpc: gRPC method
	Name, Cmd string // rpc: ModuleCommand module and command

	BatchStart, JoinDone       int64 // batch
	GStart, CallStart, CallEnd int64 // rpc

	// [logON 1204] wire: the events of one Write/Read on the connection to
	// bessd (wire.go)
	ConnID  uint64
	WireAt  int64 // when that Write/Read returned
	NEv     uint8
	WireN   uint16
	Ev      [wireMaxEvents]wireEvent
	WireBuf [wireBufSize]byte
}

type (
	batchKey struct{}
	ruleKey  struct{}
)

// ruleInfo identifies one rule goroutine. Only that goroutine touches it: its
// gRPC calls run one after the other on it, so seq needs no synchronisation.
type ruleInfo struct {
	gid    uint64
	gstart int64
	seq    uint8
}

var (
	queue    chan Record
	flushReq chan chan struct{}
	dropped  atomic.Uint64

	batchSeq atomic.Uint64
	ruleSeq  atomic.Uint64
	rpcSeq   atomic.Uint64
)

func init() {
	if !Enabled {
		return
	}
	queue = make(chan Record, queueCapacity)
	flushReq = make(chan chan struct{})
	go writerLoop()
}

// Now returns the stamp format used in Record (0 when logging is off).
func Now() int64 {
	if !Enabled {
		return 0
	}
	return time.Now().UnixNano()
}

// Log queues r without blocking; a full queue drops it and counts it.
func Log(r Record) {
	if !Enabled {
		return
	}
	select {
	case queue <- r:
	default:
		dropped.Add(1)
	}
}

// WithBatch returns a fresh batch id and ctx carrying it, so that every gRPC
// call made under ctx is written with that batch_id. ctx is returned unchanged
// (id 0) when logging is off.
func WithBatch(ctx context.Context) (context.Context, uint64) {
	if !Enabled {
		return ctx, 0
	}
	id := batchSeq.Add(1)
	return context.WithValue(ctx, batchKey{}, id), id
}

// StartRule is called first thing in a rule goroutine (addPDR, delPDR, addFAR,
// delFAR, addQER, delQER). It stamps g_start and returns ctx carrying the
// goroutine's id; the goroutine must make its gRPC calls with that ctx. ctx is
// returned unchanged when logging is off.
func StartRule(ctx context.Context) context.Context {
	if !Enabled {
		return ctx
	}
	ri := &ruleInfo{gid: ruleSeq.Add(1), gstart: time.Now().UnixNano()}
	return context.WithValue(ctx, ruleKey{}, ri)
}

// commandRequest is satisfied by bess_pb.CommandRequest (generated getters);
// an interface keeps this package free of the generated code.
type commandRequest interface {
	GetName() string
	GetCmd() string
}

// UnaryInterceptor writes one rpc line per call and sends rpc_id to bessd as
// gRPC metadata. Install it only when Enabled.
func UnaryInterceptor(ctx context.Context, method string, req, reply any,
	cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption,
) error {
	id := rpcSeq.Add(1)
	r := Record{Kind: KindRPC, RPCID: id, Method: method}
	if i := strings.LastIndexByte(method, '/'); i >= 0 {
		r.Method = method[i+1:]
	}
	if c, ok := req.(commandRequest); ok {
		r.Name, r.Cmd = c.GetName(), c.GetCmd()
	}
	if v, ok := ctx.Value(batchKey{}).(uint64); ok {
		r.BatchID = v
	}
	if ri, ok := ctx.Value(ruleKey{}).(*ruleInfo); ok {
		ri.seq++
		r.GID, r.GSeq, r.GStart = ri.gid, ri.seq, ri.gstart
	}
	ctx = metadata.AppendToOutgoingContext(ctx, RPCIDKey, strconv.FormatUint(id, 10))

	r.CallStart = time.Now().UnixNano()
	err := invoker(ctx, method, req, reply, cc, opts...)
	r.CallEnd = time.Now().UnixNano()
	r.Code = uint32(status.Code(err))
	Log(r)
	return err
}

// Flush writes out every record queued before the call (call on SIGTERM).
func Flush() {
	if !Enabled {
		return
	}
	done := make(chan struct{})
	t := time.NewTimer(flushWait)
	defer t.Stop()
	select {
	case flushReq <- done:
	case <-t.C:
		return
	}
	select {
	case <-done:
	case <-t.C:
	}
}

func writerLoop() {
	path := os.Getenv(envPath)
	if path == "" {
		path = defaultPath
	}
	var w *bufio.Writer
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		w = bufio.NewWriterSize(f, writerBufferSize)
	} // else: never take the UPF down; keep draining, write nothing
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	var lastDropped uint64
	line := make([]byte, 0, 512)
	write := func(r *Record) {
		if w == nil {
			return
		}
		line = appendRecord(line[:0], r)
		_, _ = w.Write(line)
	}
	flush := func() {
		if w == nil {
			return
		}
		if d := dropped.Load(); d != lastDropped {
			lastDropped = d
			line = append(line[:0], `{"nf":"`...)
			line = append(line, srcNF...)
			line = append(line, `","event":"dropped","total":`...)
			line = strconv.AppendUint(line, d, 10)
			line = append(line, "}\n"...)
			_, _ = w.Write(line)
		}
		_ = w.Flush()
	}
	for {
		select {
		case r := <-queue:
			write(&r)
			for n := len(queue); n > 0; n-- {
				r = <-queue
				write(&r)
			}
		case <-ticker.C:
			flush()
		case done := <-flushReq:
			for n := len(queue); n > 0; n-- {
				r := <-queue
				write(&r)
			}
			flush()
			close(done)
		}
	}
}

func appendRecord(b []byte, r *Record) []byte {
	if r.Kind == KindWire { // [logON 1204] zero or more lines
		return appendWire(b, r)
	}
	b = append(b, `{"nf":"`...)
	b = append(b, srcNF...)
	switch r.Kind {
	case KindBatch:
		b = append(b, `","kind":"batch","batch_id":`...)
		b = strconv.AppendUint(b, r.BatchID, 10)
		b = appendStr(b, "method", r.Method)
		b = append(b, `,"calls":`...)
		b = strconv.AppendInt(b, int64(r.Calls), 10)
		b = appendTime(b, "batch_start", r.BatchStart)
		b = appendTime(b, "join_done", r.JoinDone)
		b = append(b, `,"completed":`...)
		b = strconv.AppendBool(b, r.Completed)
		b = append(b, `,"succeeded":`...)
		b = strconv.AppendBool(b, r.Succeeded)
	default:
		b = append(b, `","kind":"rpc","rpc_id":`...)
		b = strconv.AppendUint(b, r.RPCID, 10)
		b = append(b, `,"batch_id":`...)
		b = strconv.AppendUint(b, r.BatchID, 10)
		b = append(b, `,"g_id":`...)
		b = strconv.AppendUint(b, r.GID, 10)
		b = append(b, `,"g_seq":`...)
		b = strconv.AppendUint(b, uint64(r.GSeq), 10)
		b = appendTime(b, "g_start", r.GStart)
		b = appendStr(b, "method", r.Method)
		b = appendStr(b, "name", r.Name)
		b = appendStr(b, "cmd", r.Cmd)
		b = appendTime(b, "call_start", r.CallStart)
		b = appendTime(b, "call_end", r.CallEnd)
		b = append(b, `,"grpc_code":`...)
		b = strconv.AppendUint(b, uint64(r.Code), 10)
	}
	return append(b, "}\n"...)
}

// appendTime writes key as RFC3339Nano UTC, the same rendering as PFCP_log.
func appendTime(b []byte, key string, ns int64) []byte {
	b = append(b, `,"`...)
	b = append(b, key...)
	b = append(b, `":"`...)
	if ns != 0 {
		b = time.Unix(0, ns).UTC().AppendFormat(b, time.RFC3339Nano)
	}
	return append(b, '"')
}

func appendStr(b []byte, key, s string) []byte {
	b = append(b, `,"`...)
	b = append(b, key...)
	b = append(b, `":`...)
	return strconv.AppendQuote(b, s)
}
