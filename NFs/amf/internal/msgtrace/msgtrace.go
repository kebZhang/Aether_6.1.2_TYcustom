// SPDX-License-Identifier: Apache-2.0

// Package msgtrace [logON 1130] carries one uplink NAS message's worker
// timeline for AMF_worker_log (Modify_PLAN/Log_PLAN_1125.md §5), copied from
// Free5gc-TYcustom.
//
// The Trace is passed explicitly through AmfUe.WorkerTrace, never looked up by
// goroutine id. nas.Dispatch creates it (T2) once the message is decoded, binds
// it to the AmfUe, and on return writes the worker line (T8) and unbinds it.
// The consumer functions the message triggers already hold that *AmfUe and add
// their (T3, T6) through ue.WorkerTrace.Track.
//
// Concurrency: in Aether one UE's NAS messages are handled on that UE's
// EventChannel goroutine, and the gmm FSM calls the consumers synchronously on
// it, so a bound Trace is only touched by that goroutine.
//
// This package must not import amf/context (context imports it). Every method
// is nil-safe: with no trace bound (logging off, or a message that is not one
// of the three logged ones) nothing is recorded and no clock is read.
package msgtrace

import "time"

// SBICall is one downstream SBI call: Before (T3) entering the consumer
// function, After (T6) when it returned.
type SBICall struct {
	Call   string
	Before time.Time
	After  time.Time
}

// Trace is one uplink NAS message's worker timeline. T8 is not stored: it is
// read when the line is written.
type Trace struct {
	UeID    string
	NasType string
	Start   time.Time // T2
	SBI     []SBICall

	// dlNasType/dlUeID: the downlink NAS message the gmm layer is about to send,
	// so ngap SendToRanUe can stamp its SCTP write time in AMF_log.
	dlNasType string
	dlUeID    string
}

// New starts a trace at T2.
func New(start time.Time) *Trace {
	return &Trace{Start: start}
}

// SetID fills in the UE id and NAS type. nil-safe.
func (t *Trace) SetID(ueID, nasType string) {
	if t == nil {
		return
	}
	t.UeID = ueID
	t.NasType = nasType
}

// AddSBI appends one downstream call. nil-safe.
func (t *Trace) AddSBI(call string, before, after time.Time) {
	if t == nil {
		return
	}
	t.SBI = append(t.SBI, SBICall{Call: call, Before: before, After: after})
}

// Track takes T3 now and returns a func that takes T6 and appends the call:
//
//	defer ue.WorkerTrace.Track("AUSF_ue-authentications")()
//
// nil-safe; on the nil path it reads no clock and allocates nothing.
func (t *Trace) Track(call string) func() {
	if t == nil {
		return noop
	}
	before := time.Now()
	return func() {
		t.AddSBI(call, before, time.Now())
	}
}

func noop() {}

// SetDLNas records the downlink NAS type and UE id about to be sent. nil-safe.
func (t *Trace) SetDLNas(nasType, ueID string) {
	if t == nil {
		return
	}
	t.dlNasType = nasType
	t.dlUeID = ueID
}

// TakeDLNas returns the pending downlink NAS type and UE id and clears them, so
// a later downlink message in the same worker pass is not logged under the
// same type. ok is false when nothing is pending or no trace is bound.
func (t *Trace) TakeDLNas() (nasType, ueID string, ok bool) {
	if t == nil || t.dlNasType == "" {
		return "", "", false
	}
	nasType, ueID = t.dlNasType, t.dlUeID
	t.dlNasType, t.dlUeID = "", ""
	return nasType, ueID, true
}
