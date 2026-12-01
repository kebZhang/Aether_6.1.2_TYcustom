// SPDX-License-Identifier: Apache-2.0

package udp

// [logON 1130] PFCP_log lines of the SMF (Modify_PLAN/Log_PLAN_1125.md §6.2).
//
//	tx  SMF -> UPF requests. send_start at SendPfcp entry, req_written at the
//	    first WriteToUDP, rsp_recv on the read goroutine, done when
//	    Transaction.Start returned; written by startTxLifeCycle (tx goroutine).
//	rx  UPF -> SMF requests. req_recv on the read goroutine, req_deq when the
//	    dispatch goroutine starts, rsp_start when the handler calls SendPfcp
//	    with the response, rsp_written at its first WriteToUDP (line written
//	    there). The request's stamps travel to the response through pendingRx,
//	    keyed by (peer, seq): handlers answer to msg.RemoteAddr with the
//	    request's sequence number. A retransmitted request is caught by
//	    findTransaction and never dispatched, so it gets no line.
//
// Everything here runs only when pfcplog.Enabled.

import (
	"sync"

	"github.com/omec-project/smf/context"
	"github.com/omec-project/smf/internal/pfcplog"
	"github.com/wmnsk/go-pfcp/message"
)

type pendingKey struct {
	peer string
	seq  uint32
}

var pendingRx sync.Map // pendingKey -> pfcplog.Record

// armTxLog stores what the log line of tx needs from SendPfcp.
func armTxLog(tx *Transaction, msg message.Message, sendStart int64) {
	switch tx.TxType {
	case SendingRequest:
		tx.seid = msg.SEID()
		tx.sendStart = sendStart
	case SendingResponse:
		var rec pfcplog.Record
		if v, ok := pendingRx.LoadAndDelete(pendingKey{peer: tx.DestAddr.String(), seq: msg.Sequence()}); ok {
			rec = v.(pfcplog.Record)
		} else {
			// No dispatch record (should not happen). A PFCP response type is
			// its request type + 1 (29.244 Table 7.3-1).
			rec = pfcplog.Record{
				Role: pfcplog.RoleRx, MsgType: msg.MessageType() - 1, Seq: msg.Sequence(),
				Local: tx.Conn.LocalAddr(), Peer: tx.DestAddr,
			}
		}
		rec.RspStart = sendStart
		rec.RspType = msg.MessageType()
		tx.rxRec = &rec
	}
}

// logTx writes the tx line of a request transaction once Start has returned.
// ue_id is looked up here, on the tx goroutine, off the request path.
func logTx(tx *Transaction, sendErr error) {
	rec := pfcplog.Record{
		Role:       pfcplog.RoleTx,
		MsgType:    tx.MessageType,
		Seq:        tx.SequenceNumber,
		SEID:       tx.seid,
		Local:      tx.Conn.LocalAddr(),
		Peer:       tx.DestAddr,
		SendStart:  tx.sendStart,
		ReqWritten: tx.reqWritten,
		RspRecv:    tx.rspRecv.Load(),
		Done:       pfcplog.Now(),
		Attempts:   tx.attempts,
	}
	if ed, ok := tx.EventData.(PfcpEventData); ok {
		rec.LSEID = ed.LSEID
	}
	switch {
	case sendErr == nil:
		rec.RspType = tx.MessageType + 1
	case rec.RspRecv == 0 && int32(tx.attempts) >= numOfResend.Load():
		rec.Outcome = pfcplog.OutcomeTimeout
	default:
		rec.Outcome = pfcplog.OutcomeError
	}
	if rec.LSEID != 0 {
		if sm := context.GetSMContextBySEID(rec.LSEID); sm != nil {
			rec.UEID = sm.Supi
		}
	}
	pfcplog.Log(rec)
}

// dispatchLogged runs dispatch for one request and keeps its rx stamps in
// pendingRx for the response. Still pending afterwards means the handler
// returned without answering: that is logged as no_rsp.
func dispatchLogged(dispatch func(*Message), msg *Message, server *PfcpServer, recv int64) {
	deq := pfcplog.Now() // req_deq: this dispatch goroutine is running
	pm := msg.PfcpMessage
	key := pendingKey{peer: msg.RemoteAddr.String(), seq: pm.Sequence()}
	pendingRx.Store(key, pfcplog.Record{
		Role:    pfcplog.RoleRx,
		MsgType: pm.MessageType(),
		Seq:     pm.Sequence(),
		SEID:    pm.SEID(),
		Local:   server.Conn.LocalAddr(),
		Peer:    msg.RemoteAddr,
		ReqRecv: recv,
		ReqDeq:  deq,
	})
	dispatch(msg)
	if v, ok := pendingRx.LoadAndDelete(key); ok {
		rec := v.(pfcplog.Record)
		rec.Outcome = pfcplog.OutcomeNoRsp
		pfcplog.Log(rec)
	}
}
