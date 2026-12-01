// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package nas

import (
	ctxt "context"
	"errors"
	"fmt"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/gmm"
	"github.com/omec-project/amf/internal/accesslog" // [logON 1130]
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("amf/nas")

func Dispatch(ctx ctxt.Context, ue *context.AmfUe, accessType models.AccessType, procedureCode int64, msg *nas.Message) error {
	// [logON 1130] AMF_worker_log T2 here, T8 when Dispatch returns (worker_log.go).
	if accesslog.Enabled {
		tr, end := startWorkerTrace(ue)
		defer end()
		// AMF_log UL line, only for a message the checks below pass on to the FSM;
		// it also binds tr to ue so the consumers add their calls to it.
		if msg.GmmMessage != nil && msg.GsmMessage == nil && ue.State[accessType] != nil {
			logUplinkNAS(ctx, ue, msg, tr)
		}
	}

	if msg.GmmMessage == nil {
		return errors.New("gmm message is nil")
	}

	if msg.GsmMessage != nil {
		return errors.New("GSM Message should include in GMM Message")
	}

	if ue.State[accessType] == nil {
		return fmt.Errorf("UE State is empty (accessType=%q). Can't send GSM Message", accessType)
	}

	msgTypeName := nas.MessageName(msg.GmmHeader.GetMessageType())
	spanName := fmt.Sprintf("AMF NAS %s", msgTypeName)

	_, span := tracer.Start(ctx, spanName,
		trace.WithAttributes(
			attribute.String("nas.accessType", string(accessType)),
			attribute.Int64("nas.procedureCode", procedureCode),
			attribute.String("nas.messageType", msgTypeName),
		),
	)
	defer span.End()

	return gmm.GmmFSM.SendEvent(ctx, ue.State[accessType], gmm.GmmMessageEvent, fsm.ArgsType{
		gmm.ArgAmfUe:         ue,
		gmm.ArgAccessType:    accessType,
		gmm.ArgNASMessage:    msg.GmmMessage,
		gmm.ArgProcedureCode: procedureCode,
	})
}
