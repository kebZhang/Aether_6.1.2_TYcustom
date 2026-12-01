// SPDX-License-Identifier: Apache-2.0
// Copyright 2020 Intel Corporation

package pfcpiface

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/omec-project/upf-epc/internal/pfcplog" // [logON 1130]
	"github.com/omec-project/upf-epc/logger"
	"github.com/omec-project/upf-epc/pfcpiface/metrics"
	"github.com/wmnsk/go-pfcp/message"
)

var errMsgUnexpectedType = errors.New("unable to parse message as type specified")

var (
	dumpRawPFCPRandRead = rand.Read
	dumpRawPFCPNow      = time.Now
)

const dumpRawPFCPCreateAttempts = 4

type HandlePFCPMsgError struct {
	Op  string
	Err error
}

func (e *HandlePFCPMsgError) Error() string {
	return "Error during " + e.Op + ": " + e.Err.Error()
}

func errUnmarshal(err error) *HandlePFCPMsgError {
	return &HandlePFCPMsgError{Op: "Unmarshal", Err: err}
}

func errProcess(err error) *HandlePFCPMsgError {
	return &HandlePFCPMsgError{Op: "Process", Err: err}
}

type Request struct {
	msg   message.Message      // Request message
	reply chan message.Message // Response message

	// [logON 1130] PFCP_log tx line. reqWritten: sender goroutine only.
	// rspRecv: stored by the reading goroutine before the reply is sent.
	reqWritten int64
	rspRecv    atomic.Int64
}

func newRequest(msg message.Message) *Request {
	return &Request{msg: msg, reply: make(chan message.Message)}
}

func (r *Request) GetResponse(done <-chan struct{}, respDuration time.Duration) (message.Message, bool) {
	respTimer := time.NewTimer(respDuration)
	select {
	case <-done:
		return nil, false
	case c := <-r.reply:
		respTimer.Stop()
		return c, false
	case <-respTimer.C:
		return nil, true
	}
}

// HandlePFCPMsg handles different types of PFCP messages.
func (pConn *PFCPConn) HandlePFCPMsg(buf []byte) {
	pConn.handlePFCPMsgAt(buf, 0)
}

// handlePFCPMsgAt is HandlePFCPMsg plus recv [logON 1130]: when buf was read
// (PFCP_log req_recv / rsp_recv; 0 = not known). It writes the rx line of each
// request it answers (pfcp_log.go); the line is only a Record handed to the
// pfcplog writer, as this goroutine handles every message of the peer.
func (pConn *PFCPConn) handlePFCPMsgAt(buf []byte, recv int64) {
	var (
		reply message.Message
		err   error
	)
	addr := UnknownString
	if pConn != nil && pConn.RemoteAddr() != nil {
		addr = pConn.RemoteAddr().String()
	}

	msg, err := message.Parse(buf)
	if err != nil {
		logger.PfcpLog.Errorf("ignoring undecodable message from %s: len=%d, hex=%x, error=%v", addr, len(buf), buf, err)

		if dumpDir := os.Getenv("PFCP_DUMP_DIR"); dumpDir != "" {
			if err2 := dumpRawPFCP(dumpDir, addr, buf); err2 != nil {
				logger.PfcpLog.Errorf("failed to dump raw PFCP from %s: %v", addr, err2)
			} else {
				logger.PfcpLog.Debugf("dumped raw PFCP from %s to %s", addr, dumpDir)
			}
		}

		if os.Getenv("PFCP_DUMP_TO_LOG") == "true" {
			b64 := base64.StdEncoding.EncodeToString(buf)
			logger.PfcpLog.Infof("PFCP_RAW_DUMP addr=%s len=%d b64=%s", addr, len(buf), b64)
		}

		return
	}

	msgType := msg.MessageTypeName()
	m := metrics.NewMessage(msgType, "Incoming")

	if pfcplog.Enabled { // [logON 1130]
		pConn.lastRecv = recv
		pConn.curRx = pConn.startRxLog(msg, recv) // nil unless msg is a request answered below
		defer func() { pConn.curRx = nil }()
	}

	switch msg.MessageType() {
	// Connection related messages
	case message.MsgTypeHeartbeatRequest:
		reply, err = pConn.handleHeartbeatRequest(msg)
	case message.MsgTypePFDManagementRequest:
		reply, err = pConn.handlePFDMgmtRequest(msg)
	case message.MsgTypeAssociationSetupRequest:
		reply, err = pConn.handleAssociationSetupRequest(msg)
		if reply != nil && err == nil && pConn.upf.enableHBTimer {
			go pConn.startHeartBeatMonitor()
		}
		// TODO: Cleanup sessions

	case message.MsgTypeAssociationReleaseRequest:
		reply, err = pConn.handleAssociationReleaseRequest(msg)
		defer pConn.Shutdown()

	// Session related messages
	case message.MsgTypeSessionEstablishmentRequest:
		reply, err = pConn.handleSessionEstablishmentRequest(msg)
	case message.MsgTypeSessionModificationRequest:
		reply, err = pConn.handleSessionModificationRequest(msg)
	case message.MsgTypeSessionDeletionRequest:
		reply, err = pConn.handleSessionDeletionRequest(msg)
	case message.MsgTypeSessionReportResponse:
		err = pConn.handleSessionReportResponse(msg)
		if pfcplog.Enabled { // [logON 1130] completes the tx line of the Session Report Request
			pConn.finishReportTxLog(msg, recv, err)
		}

	// Incoming response messages
	// TODO: Session Report Request
	case message.MsgTypeAssociationSetupResponse, message.MsgTypeHeartbeatResponse:
		pConn.handleIncomingResponse(msg)

	default:
		logger.PfcpLog.Errorf("message type: %s is not currently supported", msgType)
		return
	}

	nodeID := pConn.nodeID.remote
	// Check for errors in handling the message
	if err != nil {
		m.Finish(nodeID, "Failure")
		logger.PfcpLog.Errorf("error handling PFCP message type %s, from: %s, nodeID: %s, error: %v", msgType, addr, nodeID, err)
	} else {
		m.Finish(nodeID, "Success")
		logger.PfcpLog.Debugf("successfully processed %s, from %s, nodeID: %s", msgType, addr, nodeID)
	}

	pConn.SaveMessages(m)

	if rec := pConn.curRx; rec != nil { // [logON 1130] rx line: response stamps, then log
		if reply != nil {
			rec.RspStart = pfcplog.Now()
			rec.RspType = reply.MessageType()
			rec.RspWritten = pConn.sendPFCPMsg(reply)
		}
		pConn.finishRxLog(rec, reply, err)
		return
	}

	if reply != nil {
		pConn.SendPFCPMsg(reply)
	}
}

func (pConn *PFCPConn) SendPFCPMsg(msg message.Message) {
	pConn.sendPFCPMsg(msg)
}

// sendPFCPMsg is SendPFCPMsg that also returns [logON 1130] when the write
// returned (PFCP_log; 0 when it failed or logging is off).
func (pConn *PFCPConn) sendPFCPMsg(msg message.Message) (written int64) {
	addr := pConn.RemoteAddr().String()
	nodeID := pConn.nodeID.remote
	msgType := msg.MessageTypeName()

	m := metrics.NewMessage(msgType, "Outgoing")
	defer pConn.SaveMessages(m)

	out := make([]byte, msg.MarshalLen())

	if err := msg.MarshalTo(out); err != nil {
		m.Finish(nodeID, "Failure")
		logger.PfcpLog.Errorf("failed to marshal %s for %s, error: %v", msgType, addr, err)

		return
	}

	if _, err := pConn.Write(out); err != nil {
		m.Finish(nodeID, "Failure")
		logger.PfcpLog.Errorf("failed to transmit %v to %s, error %v", msgType, addr, err)

		return
	}
	written = pfcplog.Now() // [logON 1130]

	m.Finish(nodeID, "Success")
	logger.PfcpLog.Debugf("sent %v to %s", msgType, addr)

	return written
}

func (pConn *PFCPConn) sendPFCPRequestMessage(r *Request) (reply message.Message, timedOut bool) {
	pConn.pendingReqs.Store(r.msg.Sequence(), r)

	// [logON 1130] PFCP_log tx line (heartbeat, association setup), written on return.
	sendStart := pfcplog.Now()
	attempts := uint8(1)
	if pfcplog.Enabled {
		defer func() {
			pConn.logRequestTx(r, sendStart, attempts, reply, timedOut)
		}()
	}

	reqWritten := pConn.sendPFCPMsg(r.msg)
	if pfcplog.Enabled {
		r.reqWritten = reqWritten
	}
	retriesLeft := pConn.upf.maxReqRetries

	for {
		if reply, rc := r.GetResponse(pConn.shutdown, pConn.upf.respTimeout); rc {
			logger.PfcpLog.Debugln("request timeout, retries left:", retriesLeft)

			if retriesLeft > 0 {
				pConn.SendPFCPMsg(r.msg)
				attempts++
				retriesLeft--
			} else {
				return nil, true
			}
		} else {
			return reply, false
		}
	}
}

// dumpRawPFCP writes the raw PFCP packet bytes to a file under dumpDir.
func dumpRawPFCP(dumpDir, addr string, buf []byte) error {
	safe := filepath.Base(addr)
	var b strings.Builder
	for _, r := range safe {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	safeAddr := b.String()
	if safeAddr == "" || safeAddr == "." || safeAddr == ".." {
		safeAddr = UnknownString
	}

	// Allow per-instance dump directory when UPF_NAME is set.
	outDir := dumpDir
	if upfName := os.Getenv("UPF_NAME"); upfName != "" {
		var sb strings.Builder
		for _, r := range upfName {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
				sb.WriteRune(r)
			} else {
				sb.WriteRune('_')
			}
		}
		safeUPF := sb.String()
		if safeUPF == "" {
			safeUPF = UnknownString
		}
		outDir = filepath.Join(dumpDir, safeUPF)
	}

	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}

	pid := os.Getpid()

	// Include UPF name in filename when available (use basename of outDir)
	upfPart := filepath.Base(outDir)

	var (
		f   *os.File
		err error
	)

	for attempt := range dumpRawPFCPCreateAttempts {
		randb := make([]byte, 4)
		if _, err = dumpRawPFCPRandRead(randb); err != nil {
			// fallback to time-based low-entropy suffix if crypto/rand fails
			randb = []byte(dumpRawPFCPNow().Format("150405"))
		}
		suffix := hex.EncodeToString(randb)
		if attempt > 0 {
			suffix = fmt.Sprintf("%s_retry%d", suffix, attempt)
		}

		fname := filepath.Join(outDir, fmt.Sprintf("pfcp_%s_%s_pid%d_%s_%s.bin", upfPart, safeAddr, pid, dumpRawPFCPNow().Format("20060102T150405.000000"), suffix))

		// Use O_EXCL to avoid overwriting an existing file with the same name.
		f, err = os.OpenFile(fname, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = f.Write(buf)
	if err == nil {
		go pruneDumpDir(outDir)
	}
	return err
}

// pruneDumpDir enforces max total bytes and max file count for the given
// directory. It removes oldest files first until the directory is within
// limits. Defaults: maxBytes=100MB, maxFiles=1000.
func pruneDumpDir(dir string) {
	const (
		defaultMaxBytes = int64(100 * 1024 * 1024) // 100 MB
		defaultMaxFiles = 1000
	)

	maxBytes := defaultMaxBytes
	maxFiles := defaultMaxFiles

	if v := os.Getenv("PFCP_DUMP_MAX_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			maxBytes = n
		}
	}
	if v := os.Getenv("PFCP_DUMP_MAX_FILES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			maxFiles = n
		}
	}

	// If both limits are disabled, nothing to do.
	if maxBytes == 0 && maxFiles == 0 {
		return
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.PfcpLog.Errorf("pruneDumpDir: unable to read dir %s: %v", dir, err)
		return
	}

	type fileEntry struct {
		name string
		info os.FileInfo
		size int64
	}

	var files []fileEntry
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileEntry{name: e.Name(), info: fi, size: fi.Size()})
		total += fi.Size()
	}

	// Apply file count limit and byte limit. Sort files by ModTime ascending
	sort.Slice(files, func(i, j int) bool {
		return files[i].info.ModTime().Before(files[j].info.ModTime())
	})

	for len(files) > 0 {
		if (maxFiles == 0 || len(files) <= maxFiles) && (maxBytes == 0 || total <= maxBytes) {
			break
		}

		oldest := files[0]
		p := filepath.Join(dir, oldest.name)
		if err := os.Remove(p); err != nil {
			logger.PfcpLog.Errorf("pruneDumpDir: failed to remove %s: %v", p, err)
			break
		}
		logger.PfcpLog.Infof("pruneDumpDir: removed dump %s to enforce limits", p)
		total -= oldest.size
		files = files[1:]
	}
}
