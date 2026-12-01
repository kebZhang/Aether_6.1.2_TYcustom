// SPDX-License-Identifier: Apache-2.0

package accesslog

// [logON 1130] HTTP_log without touching Aether's HTTP/2 code (Go 1.27.1
// net/http/internal/http2, Log_PLAN_1125.md §3): times are taken around it.
//   - client: Wrap puts a RoundTripper around multiconn_transport.go's
//     transport (installed as http.DefaultTransport, which every client of this
//     NF uses) and attaches a net/http/httptrace ClientTrace to SBI requests;
//   - server: InboundLogger, a gin middleware.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// maxSniffBody caps how much of a body is read to find a UE id (the two bodies
// sniffed are well under 1 KiB).
const maxSniffBody = 8 << 10

type (
	slotKey     struct{}
	recvTimeKey struct{}
)

// Wrap returns inner itself when logging is off, so there is no extra layer.
func Wrap(inner http.RoundTripper) http.RoundTripper {
	if !Enabled {
		return inner
	}
	return &loggingRoundTripper{inner: inner}
}

// SetSlot is called by multiConnTransport.RoundTrip with the slot it picked.
// Wrap's RoundTrip put a *int32 into the request context and reads it after
// the inner RoundTrip returns -- same goroutine, so no lock. Without that
// pointer (logging off, or not an SBI request) it does nothing.
func SetSlot(ctx context.Context, slot int) {
	if !Enabled {
		return
	}
	if p, ok := ctx.Value(slotKey{}).(*int32); ok {
		*p = int32(slot)
	}
}

// WithRecvTime / RecvTime carry the AMF's SCTP read time from ngap.Dispatch to
// nas.Dispatch through the context that is already passed along that path.
func WithRecvTime(ctx context.Context, t time.Time) context.Context {
	if !Enabled || t.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, recvTimeKey{}, t)
}

func RecvTime(ctx context.Context) time.Time {
	if !Enabled || ctx == nil {
		return time.Time{}
	}
	t, _ := ctx.Value(recvTimeKey{}).(time.Time)
	return t
}

type loggingRoundTripper struct {
	inner http.RoundTripper
}

// CloseIdleConnections keeps http.Client.CloseIdleConnections reaching the
// wrapped transport, if it has the method.
func (l *loggingRoundTripper) CloseIdleConnections() {
	if c, ok := l.inner.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// clientTrace is one request's httptrace state. It is allocated per request and
// never pooled: WroteRequest can fire after RoundTrip has returned (response
// first, body still being written), so a reused one could get another
// request's time.
//
// GotConn runs on the calling goroutine (inside RoundTrip), so its fields are
// plain. WroteHeaders / WroteRequest run on the stream's write path and
// GotFirstResponseByte on the connection's read loop, so those three are
// atomics holding UnixNano (0 = never happened). Every callback only stores a
// time or a counter: WroteHeaders runs while the connection's reqHeaderMu and
// wmu are held, GotFirstResponseByte on the read loop that serves every stream
// of the connection.
type clientTrace struct {
	connID     string
	connReused bool
	gotConns   int
	slot       int32

	wroteHeaders atomic.Int64
	wroteTime    atomic.Int64
	gotFirstByte atomic.Int64
}

func nsTime(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (l *loggingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	dst, ok := sbiDst(req)
	if !ok { // not SBI (e.g. the webui config polling): pass through untouched
		return l.inner.RoundTrip(req)
	}
	method := req.Method
	uri := req.URL.String()
	ueID := sniffUEID(req)

	ct := &clientTrace{slot: -1}
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			ct.gotConns++
			if info.Conn != nil {
				ct.connID = info.Conn.LocalAddr().String()
			}
			ct.connReused = info.Reused
		},
		// First write wins, so the stamps pair with req_time on a retried request.
		WroteHeaders: func() {
			ct.wroteHeaders.CompareAndSwap(0, time.Now().UnixNano())
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			ct.wroteTime.CompareAndSwap(0, time.Now().UnixNano())
		},
		GotFirstResponseByte: func() {
			ct.gotFirstByte.Store(time.Now().UnixNano())
		},
	}
	ctx := httptrace.WithClientTrace(req.Context(), trace)
	ctx = context.WithValue(ctx, slotKey{}, &ct.slot)
	req = req.WithContext(ctx)

	reqTime := time.Now()
	resp, err := l.inner.RoundTrip(req)
	respTime := time.Now()

	retry := 0
	if ct.gotConns > 1 {
		retry = ct.gotConns - 1
	}
	// Logged on error too: a failed request has an empty conn or wrote_* stamps.
	LogHTTP(dst, method, uri, ueID, ct.connID, int(ct.slot), ct.connReused, retry,
		reqTime, nsTime(ct.wroteHeaders.Load()), nsTime(ct.wroteTime.Load()),
		nsTime(ct.gotFirstByte.Load()), respTime)
	return resp, err
}

// sbiDst reports whether req is an SBI request -- its first path segment looks
// like "n<nf>-<service>", e.g. /nudr-dr/v2/... -- and names the destination NF.
func sbiDst(req *http.Request) (string, bool) {
	if req.URL == nil {
		return "", false
	}
	seg := strings.TrimPrefix(req.URL.Path, "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	if len(seg) < 2 || seg[0] != 'n' {
		return "", false
	}
	body := seg[1:]
	dash := strings.IndexByte(body, '-')
	if dash < 2 { // also rejects e.g. "nf-instances"
		return "", false
	}
	if nf, ok := nfFromServicePrefix(body[:dash]); ok {
		return nf, true
	}
	return strings.ToUpper(body[:dash]), true
}

func nfFromServicePrefix(nf string) (string, bool) {
	switch nf {
	case "amf":
		return "AMF", true
	case "ausf":
		return "AUSF", true
	case "udm":
		return "UDM", true
	case "udr":
		return "UDR", true
	case "nrf":
		return "NRF", true
	case "pcf":
		return "PCF", true
	case "nssf":
		return "NSSF", true
	case "smf":
		return "SMF", true
	case "nef":
		return "NEF", true
	case "chf":
		return "CHF", true
	case "bsf":
		return "BSF", true
	}
	return "", false
}

// sniffUEID returns the UE id of the two client requests that carry it only in
// the body. It reads a copy from req.GetBody, never req.Body itself (that is
// what gets sent). openapi bodies are *bytes.Buffer, for which http.NewRequest
// sets GetBody; without GetBody it gives up and returns "".
func sniffUEID(req *http.Request) string {
	if req.Method != http.MethodPost || req.GetBody == nil {
		return ""
	}
	field, ok := bodyUEIDField(req.URL.Path)
	if !ok {
		return ""
	}
	rc, err := req.GetBody()
	if err != nil {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(rc, maxSniffBody))
	_ = rc.Close()
	if err != nil {
		return ""
	}
	return extractStringField(body, field)
}

// bodyUEIDField maps the two endpoints whose URI does not carry the UE id to
// the body field that does.
func bodyUEIDField(path string) (string, bool) {
	switch {
	case strings.HasSuffix(path, "/nausf-auth/v1/ue-authentications"):
		return "supiOrSuci", true
	case strings.HasSuffix(path, "/npcf-am-policy-control/v1/policies"):
		return "supi", true
	}
	return "", false
}

func extractStringField(body []byte, field string) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return ""
	}
	raw, ok := obj[field]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// InboundLogger is the server side: one line per incoming request. Register it
// right after utilLogger.NewGinWithZap and before any AddService -- gin's Use
// only affects routes registered after it.
//
// req_time is taken when this middleware starts (the handler goroutine is
// already running), resp_time when the handler chain returns. The line is
// written from a defer so a handler panic, recovered by NewGinWithZap's outer
// ginRecover, still gets one.
func InboundLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqTime := time.Now()
		r := c.Request
		method := r.Method
		uri := inboundURI(r)
		connID := r.RemoteAddr
		reqHadBody := r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
		// After reqTime: reading the body is this NF's own processing.
		ueID := sniffInboundUEID(r)
		defer func() {
			LogHTTPInbound(method, uri, ueID, connID, reqTime, time.Now(), reqHadBody)
		}()
		c.Next()
	}
}

// inboundURI rebuilds the full URI (scheme + host + path + query) so it matches
// the client line's uri.
func inboundURI(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	u := *req.URL
	if u.Host == "" {
		u.Host = req.Host
	}
	if u.Scheme == "" {
		if req.TLS != nil {
			u.Scheme = "https"
		} else {
			u.Scheme = "http"
		}
	}
	return u.String()
}

// sniffInboundUEID is sniffUEID for the server side. A server request has no
// GetBody, so the body is read and put back for the handler -- all of it, not
// just maxSniffBody, so the handler always gets the complete body.
func sniffInboundUEID(req *http.Request) string {
	if req == nil || req.Method != http.MethodPost || req.URL == nil || req.Body == nil {
		return ""
	}
	field, ok := bodyUEIDField(req.URL.Path)
	if !ok {
		return ""
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	if err != nil {
		return ""
	}
	return extractStringField(body, field)
}
