// SPDX-License-Identifier: Apache-2.0

package accesslog

// Enabled is the TYcustom log switch of this NF [logON 1130]
// (Modify_PLAN/Log_PLAN_1125.md, R1). It is all or nothing:
//   - true:  this NF writes every TYcustom log it has under /tmp
//     (HTTP_log, DB_log, AMF_log, AMF_worker_log, PFCP_log, whichever apply);
//   - false: it writes none of them, and because this is a constant the
//     compiler drops every logging branch.
//
// It is a compile-time constant: change it, then rebuild and redeploy
// (Update_Aether/build_aether_images.sh, apply_aether_images.sh). The 8 NFs and
// the upf each have this file; build_aether_images.sh refuses to build unless
// all 9 agree. Keep the line below exactly in the form
// "const Enabled = true" or "const Enabled = false": the build script reads it.
const Enabled = true
