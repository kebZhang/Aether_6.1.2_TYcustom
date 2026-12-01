// SPDX-License-Identifier: Apache-2.0

// Package pfcplog [logON 1130] writes one JSON line per PFCP request/response
// exchange between SMF and UPF to /tmp/PFCP_log.txt (override: PFCP_LOG_PATH),
// from this NF's point of view (Modify_PLAN/Log_PLAN_1125.md §6). Format and
// design follow Free5gc-TYcustom's pfcplog; the same file, apart from srcNF
// and the accesslog import, is in NFs/smf/internal/pfcplog and
// NFs/upf/internal/pfcplog.
//
// The hot path only copies a fixed-size Record onto a buffered channel and
// never blocks (a full queue drops the record and counts it); one writer
// goroutine formats the lines and owns the file. Stamps are UnixNano. This
// matters on the PFCP read goroutines (SMF: one; UPF: one per SMF peer, which
// also runs every handler): they only take clock readings and Log a Record.
//
// Join key between the two sides: direction + seq (SMF tx <-> UPF rx, UPF tx
// <-> SMF rx). msg_type and seid only cross-check. seq restarts with the SMF
// process while the UPF's log is append-only: truncate both files before a run.
// Retransmissions get no extra lines (11-30 decision).
//
// Line kinds:
//
//	role "tx"  this NF sent the request and waited for the response:
//	           send_start, req_written (first write returned), rsp_recv (read
//	           goroutine got the response), rsp_deq (always ""), done, attempts;
//	           SMF adds lseid (its local SEID) at the end.
//	role "rx"  this NF received the request and answered it:
//	           req_recv, req_deq (SMF: dispatch goroutine started; UPF ""),
//	           rsp_start, rsp_written, done (UPF: handler returned; SMF "");
//	           UPF adds fp_start, fp_done at the end (rules into bessd).
//	event "pfcp_result_consumed"  SMF only: an SM context goroutine took a PFCP
//	           result off SBIPFCPCommunicationChan (wait_start, consumed, result).
//
// A zero stamp is written as "". outcome: ok | timeout | error | no_rsp.
package pfcplog

import (
	"bufio"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/omec-project/upf-epc/internal/accesslog"
)

// srcNF is the NF this binary runs as.
const srcNF = "UPF"

// Enabled is this NF's log switch, accesslog.Enabled (internal/accesslog/switch.go).
const Enabled = accesslog.Enabled

const (
	queueCapacity    = 1 << 13
	writerBufferSize = 1 << 18
	flushInterval    = 200 * time.Millisecond
	flushWait        = 2 * time.Second

	envPath     = "PFCP_LOG_PATH"
	defaultPath = "/tmp/PFCP_log.txt"
)

// Role is the kind of line.
type Role uint8

const (
	RoleTx Role = iota + 1
	RoleRx
	RoleEvent // SMF pfcp_result_consumed
)

// Outcome of the exchange as seen by this NF.
type Outcome uint8

const (
	OutcomeOK      Outcome = iota
	OutcomeTimeout         // tx: no response after every retransmission
	OutcomeError           // tx: send failed; rx: the handler returned an error
	OutcomeNoRsp           // rx: the handler returned without sending a response
)

// Record is one line. Times are UnixNano, 0 = not reached. Copying it does not
// allocate (Local/Peer are interface values copied as they are).
type Record struct {
	Role     Role
	Outcome  Outcome
	MsgType  uint8 // request message type (29.244 Table 7.3-1)
	RspType  uint8 // response message type, 0 if none
	Attempts uint8
	Seq      uint32
	SEID     uint64 // SEID in the request header (0 if absent)
	LSEID    uint64 // SMF: its local SEID (tx lines, events)
	Local    net.Addr
	Peer     net.Addr
	UEID     string // SMF: SUPI; "" when not tied to a UE

	SendStart, ReqWritten, RspRecv        int64 // tx
	ReqRecv, ReqDeq, RspStart, RspWritten int64 // rx
	Done                                  int64
	FpStart, FpDone                       int64 // UPF rx: rules programmed into bessd

	WaitStart, Consumed int64  // event
	Result              string // event
}

var (
	queue    chan Record
	flushReq chan chan struct{}
	dropped  atomic.Uint64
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

// Dropped reports how many records were lost to a full queue.
func Dropped() uint64 { return dropped.Load() }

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
	} // else: never take the NF down; keep draining, write nothing
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	line := make([]byte, 0, 640)
	write := func(r *Record) {
		if w == nil {
			return
		}
		line = appendRecord(line[:0], r)
		_, _ = w.Write(line)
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
			if w != nil {
				_ = w.Flush()
			}
		case done := <-flushReq:
			for n := len(queue); n > 0; n-- {
				r := <-queue
				write(&r)
			}
			if w != nil {
				_ = w.Flush()
			}
			close(done)
		}
	}
}

func appendRecord(b []byte, r *Record) []byte {
	b = append(b, `{"nf":"`...)
	b = append(b, srcNF...)
	if r.Role == RoleEvent {
		b = append(b, `","event":"pfcp_result_consumed","lseid":`...)
		b = strconv.AppendUint(b, r.LSEID, 10)
		b = appendStr(b, "ue_id", r.UEID)
		b = appendTime(b, "wait_start", r.WaitStart)
		b = appendTime(b, "consumed", r.Consumed)
		b = appendStr(b, "result", r.Result)
		return append(b, "}\n"...)
	}
	b = append(b, `","role":"`...)
	b = append(b, roleName(r.Role)...)
	b = append(b, `","msg":"`...)
	b = append(b, msgName(r.MsgType)...)
	b = append(b, `","msg_type":`...)
	b = strconv.AppendUint(b, uint64(r.MsgType), 10)
	b = append(b, `,"seq":`...)
	b = strconv.AppendUint(b, uint64(r.Seq), 10)
	b = append(b, `,"seid":`...)
	b = strconv.AppendUint(b, r.SEID, 10)
	b = appendStr(b, "local", addrString(r.Local))
	b = appendStr(b, "peer", addrString(r.Peer))
	b = appendStr(b, "ue_id", r.UEID)
	switch r.Role {
	case RoleTx:
		b = appendTime(b, "send_start", r.SendStart)
		b = appendTime(b, "req_written", r.ReqWritten)
		b = appendTime(b, "rsp_recv", r.RspRecv)
		b = appendTime(b, "rsp_deq", 0)
		b = appendTime(b, "done", r.Done)
		b = append(b, `,"attempts":`...)
		b = strconv.AppendUint(b, uint64(r.Attempts), 10)
	case RoleRx:
		b = appendTime(b, "req_recv", r.ReqRecv)
		b = appendTime(b, "req_deq", r.ReqDeq)
		b = appendTime(b, "rsp_start", r.RspStart)
		b = appendTime(b, "rsp_written", r.RspWritten)
		b = appendTime(b, "done", r.Done)
	}
	b = append(b, `,"rsp_msg_type":`...)
	b = strconv.AppendUint(b, uint64(r.RspType), 10)
	b = append(b, `,"outcome":"`...)
	b = append(b, outcomeName(r.Outcome)...)
	b = append(b, '"')
	// Aether-only fields, at the end so the Free5gc-TYcustom ones keep their order.
	if srcNF == "SMF" && r.Role == RoleTx {
		b = append(b, `,"lseid":`...)
		b = strconv.AppendUint(b, r.LSEID, 10)
	}
	if srcNF == "UPF" && r.Role == RoleRx {
		b = appendTime(b, "fp_start", r.FpStart)
		b = appendTime(b, "fp_done", r.FpDone)
	}
	return append(b, "}\n"...)
}

// appendTime writes key as RFC3339Nano UTC, the same rendering as HTTP_log.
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

func addrString(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

func roleName(r Role) string {
	switch r {
	case RoleTx:
		return "tx"
	case RoleRx:
		return "rx"
	}
	return "unknown"
}

func outcomeName(o Outcome) string {
	switch o {
	case OutcomeOK:
		return "ok"
	case OutcomeTimeout:
		return "timeout"
	case OutcomeError:
		return "error"
	case OutcomeNoRsp:
		return "no_rsp"
	}
	return "unknown"
}

// msgName follows 3GPP TS 29.244 Table 7.3-1.
func msgName(t uint8) string {
	switch t {
	case 1:
		return "HeartbeatRequest"
	case 2:
		return "HeartbeatResponse"
	case 3:
		return "PFDManagementRequest"
	case 4:
		return "PFDManagementResponse"
	case 5:
		return "AssociationSetupRequest"
	case 6:
		return "AssociationSetupResponse"
	case 7:
		return "AssociationUpdateRequest"
	case 8:
		return "AssociationUpdateResponse"
	case 9:
		return "AssociationReleaseRequest"
	case 10:
		return "AssociationReleaseResponse"
	case 11:
		return "VersionNotSupportedResponse"
	case 12:
		return "NodeReportRequest"
	case 13:
		return "NodeReportResponse"
	case 14:
		return "SessionSetDeletionRequest"
	case 15:
		return "SessionSetDeletionResponse"
	case 50:
		return "SessionEstablishmentRequest"
	case 51:
		return "SessionEstablishmentResponse"
	case 52:
		return "SessionModificationRequest"
	case 53:
		return "SessionModificationResponse"
	case 54:
		return "SessionDeletionRequest"
	case 55:
		return "SessionDeletionResponse"
	case 56:
		return "SessionReportRequest"
	case 57:
		return "SessionReportResponse"
	}
	return "Unknown"
}
