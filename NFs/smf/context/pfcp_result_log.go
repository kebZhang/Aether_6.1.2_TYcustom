// SPDX-License-Identifier: Apache-2.0

package context

import "github.com/omec-project/smf/internal/pfcplog"

// WaitPFCPResult [logON 1130] takes the next PFCP result off
// SBIPFCPCommunicationChan, exactly like `<-smContext.SBIPFCPCommunicationChan`,
// and with logging on also writes a PFCP_log "pfcp_result_consumed" event
// (Modify_PLAN/Log_PLAN_1125.md §6.2): wait_start when this goroutine began
// waiting, consumed when it got the result. Between the UPF's response (tx
// line's done) and consumed lie the PFCP dispatch goroutine and handler that
// feed the channel. The event joins the SM context's tx lines by lseid and
// time. Only a Record is queued here; the line is formatted by the writer.
func (smContext *SMContext) WaitPFCPResult() PFCPSessionResponseStatus {
	if !pfcplog.Enabled {
		return <-smContext.SBIPFCPCommunicationChan
	}
	lseid := smContext.logLocalSEID()
	start := pfcplog.Now()
	r := <-smContext.SBIPFCPCommunicationChan
	pfcplog.Log(pfcplog.Record{
		Role:      pfcplog.RoleEvent,
		LSEID:     lseid,
		UEID:      smContext.Supi,
		WaitStart: start,
		Consumed:  pfcplog.Now(),
		Result:    pfcpResultName(r),
	})
	return r
}

// logLocalSEID is the session's local SEID for the log: the smallest one when
// the session has PFCP contexts on several UPFs (one UPF: its only one).
func (smContext *SMContext) logLocalSEID() uint64 {
	var seid uint64
	for _, p := range smContext.PFCPContext {
		if p != nil && p.LocalSEID != 0 && (seid == 0 || p.LocalSEID < seid) {
			seid = p.LocalSEID
		}
	}
	return seid
}

func pfcpResultName(s PFCPSessionResponseStatus) string {
	switch s {
	case SessionUpdateSuccess:
		return "SessionUpdateSuccess"
	case SessionUpdateFailed:
		return "SessionUpdateFailed"
	case SessionReleaseSuccess:
		return "SessionReleaseSuccess"
	case SessionReleaseFailed:
		return "SessionReleaseFailed"
	case SessionUpdateTimeout:
		return "SessionUpdateTimeout"
	case SessionReleaseTimeout:
		return "SessionReleaseTimeout"
	case SessionEstablishSuccess:
		return "SessionEstablishSuccess"
	case SessionEstablishFailed:
		return "SessionEstablishFailed"
	case SessionEstablishTimeout:
		return "SessionEstablishTimeout"
	}
	return "Unknown"
}
