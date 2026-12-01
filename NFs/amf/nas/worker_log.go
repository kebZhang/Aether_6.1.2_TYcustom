// SPDX-License-Identifier: Apache-2.0

package nas

// [logON 1130] AMF_log (UL lines) and AMF_worker_log, Modify_PLAN/Log_PLAN_1125.md §5.
//
// Both are written from nas.Dispatch, not HandleNAS: for a new UE (every
// initial RegistrationRequest) HandleNAS only queues the raw NAS PDU on the
// UE's EventChannel and returns; the message is decoded and handled -- AUSF
// call included -- later in DispatchMsg. Both paths end in Dispatch with the
// message decoded and the ctx (carrying the SCTP read time) passed along.

import (
	ctxt "context"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/internal/accesslog"
	"github.com/omec-project/amf/internal/msgtrace"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/nas/v2/nasConvert"
	"github.com/omec-project/nas/v2/nasMessage"
)

// startWorkerTrace begins the worker timeline of one NAS message (T2) and
// returns the func that ends it (T8): it writes the worker line -- only for the
// three logged message types, i.e. when logUplinkNAS set NasType -- and unbinds
// the trace from the UE. Call only with accesslog.Enabled.
func startWorkerTrace(ue *context.AmfUe) (*msgtrace.Trace, func()) {
	tr := msgtrace.New(time.Now()) // T2
	return tr, func() {
		if tr.NasType != "" {
			accesslog.LogWorker(tr.UeID, tr.NasType, tr.Start, time.Now(), toSBIViews(tr.SBI)) // T8
		}
		if ue != nil && ue.WorkerTrace == tr {
			ue.WorkerTrace = nil
		}
	}
}

// logUplinkNAS writes the UL line of the three uplink messages of interest
// with their SCTP read time, then names the worker trace and binds it to the
// UE so the consumer functions this message triggers add their calls to it.
// A message without an SCTP read time in ctx (e.g. one that came in over SBI)
// gets neither line, as in Free5gc-TYcustom. Call only with accesslog.Enabled.
func logUplinkNAS(ctx ctxt.Context, ue *context.AmfUe, msg *nas.Message, tr *msgtrace.Trace) {
	if ue == nil || msg == nil || msg.GmmMessage == nil {
		return
	}
	var nasType string
	switch msg.GmmHeader.GetMessageType() {
	case nas.MsgTypeRegistrationRequest:
		nasType = "RegistrationRequest"
	case nas.MsgTypeAuthenticationResponse:
		nasType = "AuthenticationResponse"
	case nas.MsgTypeSecurityModeComplete:
		nasType = "SecurityModeComplete"
	default:
		return
	}
	recvTime := accesslog.RecvTime(ctx)
	if recvTime.IsZero() {
		return
	}
	ueID := ue.GetSupi()
	if ueID == "" {
		ueID = ue.Suci
	}
	// The first RegistrationRequest arrives before the AmfUe has a SUCI; read it
	// from the message itself (read-only, for the log only).
	if ueID == "" && nasType == "RegistrationRequest" {
		if suci, ok := suciFromRegistrationRequest(msg); ok {
			ueID = suci
		}
	}
	accesslog.LogNGAP("UL", nasType, ueID, recvTime)
	tr.SetID(ueID, nasType)
	ue.WorkerTrace = tr
}

func suciFromRegistrationRequest(msg *nas.Message) (suci string, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			suci, ok = "", false
		}
	}()
	if msg.RegistrationRequest == nil {
		return "", false
	}
	contents := msg.RegistrationRequest.MobileIdentity5GS.GetMobileIdentity5GSContents()
	if len(contents) < 1 || nasConvert.GetTypeOfIdentity(contents[0]) != nasMessage.MobileIdentity5GSTypeSuci {
		return "", false
	}
	s, plmnID, err := nasConvert.SuciToString(contents)
	if err != nil || plmnID == "" || s == "" {
		return "", false
	}
	return s, true
}

// toSBIViews converts the trace's calls for accesslog, which does not import
// msgtrace.
func toSBIViews(calls []msgtrace.SBICall) []accesslog.SBIView {
	if len(calls) == 0 {
		return nil
	}
	views := make([]accesslog.SBIView, len(calls))
	for i, c := range calls {
		views[i] = accesslog.SBIView{Call: c.Call, Before: c.Before, After: c.After}
	}
	return views
}
