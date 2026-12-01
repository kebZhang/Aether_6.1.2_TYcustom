// SPDX-License-Identifier: Apache-2.0

// Package accesslog [logON 1130] writes this NF's TYcustom JSON Lines logs
// (Modify_PLAN/Log_PLAN_1125.md):
//
//	HTTP_log.txt        every outgoing SBI request (client view) and every incoming
//	                    one (server view)            HTTP_LOG_PATH
//	DB_log.txt          every MongoDB operation (UDR, NRF)   DB_LOG_PATH
//	AMF_log.txt         NAS messages at the SCTP boundary (AMF)   NGAP_LOG_PATH
//	AMF_worker_log.txt  one line per uplink NAS message the AMF worker handled
//	                    (AMF)                            WORKER_LOG_PATH
//
// The defaults are under /tmp; the env vars override them. Field names and join
// keys follow Free5gc-TYcustom; fields Aether cannot provide are written empty
// (time) or 0 (number).
//
// Design (same as Free5gc-TYcustom): the hot path formats one line into a
// pooled buffer and hands it to a buffered channel without blocking -- a full
// queue drops the line and counts it (Dropped). A single writer goroutine owns
// every file (bufio 1 MiB, flushed every 200 ms, no fsync), so lines never
// interleave. A file is opened on its first line, so an NF that never writes,
// say, AMF_log gets no empty AMF_log.txt.
//
// Everything here is off when Enabled (switch.go) is false: no channel, no
// goroutine, no file, and every Log* returns at once.
package accesslog

import (
	"bufio"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// srcNF is the NF this binary runs as: src of its client lines, dst of its
// server lines, nf of its DB / AMF lines.
const srcNF = "AUSF"

type recKind uint8

const (
	kindHTTP recKind = iota
	kindDB
	kindNGAP
	kindWorker
	numKinds
)

var kindFiles = [numKinds]struct{ env, def string }{
	kindHTTP:   {"HTTP_LOG_PATH", "/tmp/HTTP_log.txt"},
	kindDB:     {"DB_LOG_PATH", "/tmp/DB_log.txt"},
	kindNGAP:   {"NGAP_LOG_PATH", "/tmp/AMF_log.txt"},
	kindWorker: {"WORKER_LOG_PATH", "/tmp/AMF_worker_log.txt"},
}

const (
	// queueCapacity: 1<<18 lines is ~6 s of backlog at ~40k lines/s (RQ2000,
	// ~20 UDR lines per UE). Each element holds a pointer, so the whole buffer
	// is scanned on every GC cycle; free5gc's 1<<21 would be 32 MiB of that.
	// Check Dropped() == 0 after a run.
	queueCapacity    = 1 << 18
	writerBufferSize = 1 << 20 // 1 MiB per file
	flushInterval    = 200 * time.Millisecond
	flushWait        = 2 * time.Second // Flush never holds shutdown longer than this

	// Initial line capacities, measured in Free5gc-TYcustom (see LineReallocs).
	httpLineCap   = 768
	serverLineCap = 512
	dbLineCap     = 320
	ngapLineCap   = 160
)

// record is one formatted line queued for the writer.
type record struct {
	kind recKind
	line *[]byte // pooled; owned by the writer once enqueued
}

var (
	queue       chan record
	flushReq    chan chan struct{}
	dropped     atomic.Uint64
	lineRealloc atomic.Uint64

	// linePool recycles line buffers. Ownership is linear: a builder takes one,
	// fills it, enqueues it; the writer returns it after copying the bytes into
	// the file's bufio. A dropped line is simply not returned.
	linePool sync.Pool
)

func init() {
	if !Enabled {
		return
	}
	queue = make(chan record, queueCapacity)
	flushReq = make(chan chan struct{})
	go writerLoop()
}

func getLine(capHint int) *[]byte {
	if v := linePool.Get(); v != nil {
		bp := v.(*[]byte)
		if cap(*bp) >= capHint {
			*bp = (*bp)[:0]
			return bp
		}
		*bp = make([]byte, 0, capHint)
		return bp
	}
	b := make([]byte, 0, capHint)
	return &b
}

func putLine(bp *[]byte) {
	*bp = (*bp)[:0]
	linePool.Put(bp)
}

// enqueue hands a line to the writer without ever blocking the caller.
func enqueue(kind recKind, line *[]byte) {
	select {
	case queue <- record{kind: kind, line: line}:
	default:
		dropped.Add(1)
	}
}

// Dropped reports how many lines were lost to a full queue. Must be 0 after a run.
func Dropped() uint64 { return dropped.Load() }

// LineReallocs reports how many client HTTP lines outgrew httpLineCap. Anything
// other than 0 means the capacity is mis-sized.
func LineReallocs() uint64 { return lineRealloc.Load() }

// Flush writes out every line queued before the call. Call it on SIGTERM before
// os.Exit. It returns at once when logging is off, and after flushWait at most.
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

type sink struct {
	f      *os.File
	w      *bufio.Writer
	failed bool // open failed: drop this kind's lines, never take the NF down
}

func writerLoop() {
	var sinks [numKinds]sink
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case rec := <-queue:
			writeRec(&sinks, rec)
			for n := len(queue); n > 0; n-- { // batch whatever is already queued
				writeRec(&sinks, <-queue)
			}
		case <-ticker.C:
			flushSinks(&sinks)
		case done := <-flushReq:
			drainQueue(&sinks)
			flushSinks(&sinks)
			close(done)
		}
	}
}

func drainQueue(sinks *[numKinds]sink) {
	for {
		select {
		case rec := <-queue:
			writeRec(sinks, rec)
		default:
			return
		}
	}
}

func flushSinks(sinks *[numKinds]sink) {
	for i := range sinks {
		if sinks[i].w != nil {
			_ = sinks[i].w.Flush()
		}
	}
}

func writeRec(sinks *[numKinds]sink, rec record) {
	s := &sinks[rec.kind]
	if s.w == nil && !s.failed {
		path := os.Getenv(kindFiles[rec.kind].env)
		if path == "" {
			path = kindFiles[rec.kind].def
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			s.failed = true
		} else {
			s.f = f
			s.w = bufio.NewWriterSize(f, writerBufferSize)
		}
	}
	if s.w != nil {
		_, _ = s.w.Write(*rec.line)
		_ = s.w.WriteByte('\n')
	}
	putLine(rec.line)
}

// --- JSON line builders (by hand: no reflection, no fmt) ---------------------

func appendJSONString(b []byte, s string) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		default:
			if c < 0x20 {
				const hex = "0123456789abcdef"
				b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
			} else {
				b = append(b, c)
			}
		}
	}
	return append(b, '"')
}

// appendKey writes `,"key":`. Keys are compile-time literals from [a-z0-9_],
// so they are copied without escaping.
func appendKey(b []byte, key string, first bool) []byte {
	if !first {
		b = append(b, ',')
	}
	b = append(b, '"')
	b = append(b, key...)
	return append(b, '"', ':')
}

func appendKV(b []byte, key, val string, first bool) []byte {
	b = appendKey(b, key, first)
	return appendJSONString(b, val)
}

func appendKVBool(b []byte, key string, val bool, first bool) []byte {
	b = appendKey(b, key, first)
	if val {
		return append(b, "true"...)
	}
	return append(b, "false"...)
}

func appendKVInt(b []byte, key string, val int, first bool) []byte {
	b = appendKey(b, key, first)
	return strconv.AppendInt(b, int64(val), 10)
}

// appendKVTime writes RFC3339Nano UTC; the zero time is written as "".
func appendKVTime(b []byte, key string, t time.Time, first bool) []byte {
	b = appendKey(b, key, first)
	b = append(b, '"')
	if !t.IsZero() {
		b = t.UTC().AppendFormat(b, time.RFC3339Nano)
	}
	return append(b, '"')
}

func appendDurUs(b []byte, key string, d time.Duration) []byte {
	b = appendKey(b, key, false)
	return strconv.AppendInt(b, d.Microseconds(), 10)
}

// --- the line kinds ----------------------------------------------------------

// LogHTTP writes one client line: this NF sent a request and got the response
// (or an error). Keys and their order are Free5gc-TYcustom's; Aether's HTTP/2
// is the Go standard library's and is not modified, so the fields it cannot
// provide are fixed: stream_id 0, req_header_mu_{start,acq,rel}_time "". The
// new key wrote_headers (httptrace WroteHeaders: request headers written while
// reqHeaderMu is still held) stands in for req_header_mu_rel_time.
//   - connID: local "ip:port" of the connection (httptrace GotConn); "" if none
//   - connSlot: multiconn_transport.go slot that carried it, -1 if unknown
//   - retryCount: GotConn calls - 1 (0 = one attempt)
func LogHTTP(dstNF, method, uri, ueID, connID string, connSlot int, connReused bool, retryCount int,
	reqTime, wroteHeaders, wroteTime, gotFirstByte, respTime time.Time,
) {
	if !Enabled {
		return
	}
	bp := getLine(httpLineCap)
	b := *bp
	b = append(b, '{')
	b = appendKV(b, "src", srcNF, true)
	b = appendKV(b, "dst", dstNF, false)
	b = appendKV(b, "method", method, false)
	b = appendKV(b, "uri", uri, false)
	b = appendKV(b, "ue_id", ueID, false)
	b = appendKV(b, "conn", connID, false)
	b = appendKVInt(b, "conn_slot", connSlot, false)
	b = appendKVBool(b, "conn_reused", connReused, false)
	b = appendKVInt(b, "stream_id", 0, false)
	b = appendKVInt(b, "retry_count", retryCount, false)
	b = appendKVTime(b, "req_time", reqTime, false)
	b = appendKVTime(b, "req_header_mu_start_time", time.Time{}, false)
	b = appendKVTime(b, "req_header_mu_acq_time", time.Time{}, false)
	b = appendKVTime(b, "req_header_mu_rel_time", time.Time{}, false)
	b = appendKVTime(b, "wrote_headers", wroteHeaders, false)
	b = appendKVTime(b, "wrote_time", wroteTime, false)
	b = appendKVTime(b, "got_first_byte", gotFirstByte, false)
	b = appendKVTime(b, "resp_time", respTime, false)
	b = appendDurUs(b, "latency_us", respTime.Sub(reqTime))
	b = append(b, '}')
	if len(b) > httpLineCap {
		lineRealloc.Add(1)
	}
	*bp = b
	enqueue(kindHTTP, bp)
}

// LogHTTPInbound writes one server line: this NF received a request and its
// handler finished. src is "NaN" (the sender is not known server-side); conn is
// Request.RemoteAddr, the same string the sender logs as its own conn. Fixed
// because Aether's HTTP/2 is not modified: server_request_id 0, stream_id 0,
// server_handler_go_time "", recvwholereq "".
//   - reqTime: the gin middleware started (handler goroutine already running)
//   - respTime: the handler returned (the response is sent after this)
func LogHTTPInbound(method, uri, ueID, connID string, reqTime, respTime time.Time, reqHadBody bool) {
	if !Enabled {
		return
	}
	bp := getLine(serverLineCap)
	b := *bp
	b = append(b, '{')
	b = appendKV(b, "src", "NaN", true)
	b = appendKV(b, "dst", srcNF, false)
	b = appendKV(b, "method", method, false)
	b = appendKV(b, "uri", uri, false)
	b = appendKV(b, "ue_id", ueID, false)
	b = appendKVInt(b, "server_request_id", 0, false)
	b = appendKV(b, "conn", connID, false)
	b = appendKVInt(b, "stream_id", 0, false)
	b = appendKVTime(b, "server_handler_go_time", time.Time{}, false)
	b = appendKVTime(b, "req_time", reqTime, false)
	b = appendKVTime(b, "resp_time", respTime, false)
	b = appendKVTime(b, "recvwholereq", time.Time{}, false)
	b = appendKVBool(b, "req_had_body", reqHadBody, false)
	b = appendDurUs(b, "latency_us", respTime.Sub(reqTime))
	b = append(b, '}')
	*bp = b
	enqueue(kindHTTP, bp)
}

// LogDB writes one MongoDB operation (see internal/dbtrace).
func LogDB(mongo, resource, operation, ueID string, reqTime, respTime time.Time) {
	if !Enabled {
		return
	}
	bp := getLine(dbLineCap)
	b := *bp
	b = append(b, '{')
	b = appendKV(b, "nf", srcNF, true)
	b = appendKV(b, "mongo", mongo, false)
	b = appendKV(b, "resource", resource, false)
	b = appendKV(b, "operation", operation, false)
	b = appendKV(b, "ue_id", ueID, false)
	b = appendKVTime(b, "req_time", reqTime, false)
	b = appendKVTime(b, "resp_time", respTime, false)
	b = appendDurUs(b, "latency_us", respTime.Sub(reqTime))
	b = append(b, '}')
	*bp = b
	enqueue(kindDB, bp)
}

// LogNGAP writes one NAS message at the AMF<->gNB SCTP boundary: direction "UL"
// (stamped when the SCTP read returned) or "DL" (after the SCTP write returned).
func LogNGAP(direction, nasType, ueID string, sctpTime time.Time) {
	if !Enabled {
		return
	}
	bp := getLine(ngapLineCap)
	b := *bp
	b = append(b, '{')
	b = appendKV(b, "nf", srcNF, true)
	b = appendKV(b, "dir", direction, false)
	b = appendKV(b, "nas_type", nasType, false)
	b = appendKV(b, "ue_id", ueID, false)
	b = appendKVTime(b, "sctp_time", sctpTime, false)
	b = append(b, '}')
	*bp = b
	enqueue(kindNGAP, bp)
}

// SBIView is one downstream SBI call of a worker line (mirrors msgtrace.SBICall,
// defined here so accesslog does not import msgtrace).
type SBIView struct {
	Call   string
	Before time.Time
	After  time.Time
}

// LogWorker writes one uplink NAS message's worker timeline: t_start (T2) and
// t_end (T8) bracket its handling, sbi lists each downstream call with before
// (T3) and after (T6).
func LogWorker(ueID, nasType string, start, end time.Time, sbi []SBIView) {
	if !Enabled {
		return
	}
	bp := getLine(384 + len(sbi)*160)
	b := *bp
	b = append(b, '{')
	b = appendKV(b, "nf", srcNF, true)
	b = appendKV(b, "ue_id", ueID, false)
	b = appendKV(b, "nas_type", nasType, false)
	b = appendKVTime(b, "t_start", start, false)
	b = appendKVTime(b, "t_end", end, false)
	b = appendKey(b, "sbi", false)
	b = append(b, '[')
	for i := range sbi {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '{')
		b = appendKV(b, "call", sbi[i].Call, true)
		b = appendKVTime(b, "before", sbi[i].Before, false)
		b = appendKVTime(b, "after", sbi[i].After, false)
		b = append(b, '}')
	}
	b = append(b, ']', '}')
	*bp = b
	enqueue(kindWorker, bp)
}
