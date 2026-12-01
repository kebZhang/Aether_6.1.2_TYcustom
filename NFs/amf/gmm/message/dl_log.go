// SPDX-License-Identifier: Apache-2.0

package message

import "github.com/omec-project/amf/context"

// dlUeID [logON 1130] is the ue_id of an AMF_log DL line: SUPI, else SUCI.
func dlUeID(ue *context.AmfUe) string {
	if ue == nil {
		return ""
	}
	if s := ue.GetSupi(); s != "" {
		return s
	}
	return ue.Suci
}
