// SPDX-License-Identifier: Apache-2.0

package pfcpiface

// [logON 1130] PFCP_log lines of the UPF (Modify_PLAN/Log_PLAN_1125.md §6.3).
//
//	rx  SMF -> UPF requests, on the goroutine that reads and handles this
//	    peer's messages: req_recv when the read returned, rsp_start/rsp_written
//	    around the response write, done when handling ended; fp_start/fp_done
//	    bracket the datapath calls of a session request (rules into bessd).
//	    req_deq stays "": there is no queue between reading and handling.
//	tx  UPF -> SMF requests: heartbeat and association setup through
//	    sendPFCPRequestMessage (rsp_recv set by handleIncomingResponse), and
//	    the fire-and-forget Session Report Request (handleDigestReport keeps
//	    its stamps in pendingTx until the response is handled).
//
// The reading goroutine only takes clock readings and hands fixed Records to
// pfcplog; the writer goroutine formats them. Everything here runs only when
// pfcplog.Enabled.

import (
	"github.com/omec-project/upf-epc/internal/pfcplog"
	"github.com/wmnsk/go-pfcp/message"
)

// startRxLog returns the rx record for a request this UPF answers, nil for
// anything else.
func (pConn *PFCPConn) startRxLog(msg message.Message, recv int64) *pfcplog.Record {
	switch msg.MessageType() {
	case message.MsgTypeHeartbeatRequest, message.MsgTypePFDManagementRequest,
		message.MsgTypeAssociationSetupRequest, message.MsgTypeAssociationReleaseRequest,
		message.MsgTypeSessionEstablishmentRequest, message.MsgTypeSessionModificationRequest,
		message.MsgTypeSessionDeletionRequest:
	default:
		return nil
	}
	return &pfcplog.Record{
		Role:    pfcplog.RoleRx,
		MsgType: msg.MessageType(),
		Seq:     msg.Sequence(),
		SEID:    msg.SEID(),
		Local:   pConn.LocalAddr(),
		Peer:    pConn.RemoteAddr(),
		ReqRecv: recv,
	}
}

func (pConn *PFCPConn) finishRxLog(rec *pfcplog.Record, reply message.Message, err error) {
	rec.Done = pfcplog.Now()
	switch {
	case err != nil:
		rec.Outcome = pfcplog.OutcomeError
	case reply == nil:
		rec.Outcome = pfcplog.OutcomeNoRsp
	}
	pfcplog.Log(*rec)
}

// fpBegin / fpEnd bracket one datapath call of the request being handled:
//
//	fp := pConn.fpBegin()
//	cause := upf.SendMsgToUPF(...)
//	pConn.fpEnd(fp)
//
// fp_start keeps the first call's start, fp_done the last call's end. Both
// are no-ops (no clock read) when logging is off or no rx record is open.
func (pConn *PFCPConn) fpBegin() int64 {
	if !pfcplog.Enabled || pConn.curRx == nil {
		return 0
	}
	return pfcplog.Now()
}

func (pConn *PFCPConn) fpEnd(start int64) {
	if start == 0 || pConn.curRx == nil {
		return
	}
	if pConn.curRx.FpStart == 0 {
		pConn.curRx.FpStart = start
	}
	pConn.curRx.FpDone = pfcplog.Now()
}

// fpEndCause is fpEnd for a datapath call written inline in a condition; it
// returns cause unchanged. Go evaluates call arguments left to right, so
//
//	pConn.fpEndCause(pConn.fpBegin(), upf.SendMsgToUPF(...))
//
// takes the start before the datapath call and the end after it.
func (pConn *PFCPConn) fpEndCause(start int64, cause uint8) uint8 {
	pConn.fpEnd(start)
	return cause
}

// logRequestTx writes the tx line of a request sent through
// sendPFCPRequestMessage, when it returns.
func (pConn *PFCPConn) logRequestTx(r *Request, sendStart int64, attempts uint8, reply message.Message, timedOut bool) {
	rec := pfcplog.Record{
		Role:       pfcplog.RoleTx,
		MsgType:    r.msg.MessageType(),
		Seq:        r.msg.Sequence(),
		SEID:       r.msg.SEID(),
		Local:      pConn.LocalAddr(),
		Peer:       pConn.RemoteAddr(),
		SendStart:  sendStart,
		ReqWritten: r.reqWritten,
		RspRecv:    r.rspRecv.Load(),
		Done:       pfcplog.Now(),
		Attempts:   attempts,
	}
	switch {
	case reply != nil:
		rec.RspType = reply.MessageType()
	case timedOut:
		rec.Outcome = pfcplog.OutcomeTimeout
	default: // the connection shut down while waiting
		rec.Outcome = pfcplog.OutcomeError
	}
	pfcplog.Log(rec)
}

// sendReportRequest sends a Session Report Request (fire and forget, as
// before) and keeps its tx stamps until finishReportTxLog sees the response.
// A request that never gets one leaves no line.
func (pConn *PFCPConn) sendReportRequest(msg message.Message) {
	if !pfcplog.Enabled {
		pConn.SendPFCPMsg(msg)
		return
	}
	sendStart := pfcplog.Now()
	written := pConn.sendPFCPMsg(msg)
	pConn.pendingTx.Store(msg.Sequence(), pfcplog.Record{
		Role:       pfcplog.RoleTx,
		MsgType:    msg.MessageType(),
		Seq:        msg.Sequence(),
		SEID:       msg.SEID(),
		Local:      pConn.LocalAddr(),
		Peer:       pConn.RemoteAddr(),
		SendStart:  sendStart,
		ReqWritten: written,
		Attempts:   1,
	})
}

// finishReportTxLog completes and writes the tx line of the Session Report
// Request a Session Report Response answers; done is when its handler returned.
func (pConn *PFCPConn) finishReportTxLog(rsp message.Message, recv int64, err error) {
	v, ok := pConn.pendingTx.LoadAndDelete(rsp.Sequence())
	if !ok {
		return
	}
	rec := v.(pfcplog.Record)
	rec.RspRecv = recv
	rec.RspType = rsp.MessageType()
	rec.Done = pfcplog.Now()
	if err != nil {
		rec.Outcome = pfcplog.OutcomeError
	}
	pfcplog.Log(rec)
}
