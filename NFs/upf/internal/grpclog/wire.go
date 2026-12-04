// SPDX-License-Identifier: Apache-2.0

package grpclog

// [logON 1204] wire lines (Modify_PLAN/Debug_UPF_planv1_1204.md): for every
// gRPC call to bessd, when its request was fully written into the
// pfcpiface<->bessd TCP connection (req_arrive; loopback, so bessd can read it
// a few us later) and when its response was fully read off that connection by
// grpc-go's reader goroutine (rsp_arrive).
//
// Dial wraps the connection. Its Write runs on grpc-go's loopy writer
// goroutine (the only writer once the client preface is out), its
// ReadOnReady/Read on the transport's reader goroutine. Both take one clock
// reading per call, follow the HTTP/2 frame headers across calls and queue the
// events of that call in Record (KindWire). The writer goroutine HPACK-decodes
// the request header blocks in write order to map a stream to the rpc_id that
// UnaryInterceptor put in x-ty-rpc-id, and writes one wire line once both
// ends of a stream are known.

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/http2/hpack"
	"google.golang.org/grpc/mem"
)

const (
	wireMaxEvents = 16  // events in one KindWire Record
	wireBufSize   = 512 // header block bytes in one KindWire Record

	clientPrefaceLen = 24 // "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n", written before the first frame

	frameData         = 0x0
	frameHeaders      = 0x1
	frameRSTStream    = 0x3
	frameContinuation = 0x9

	flagEndStream  = 0x1
	flagEndHeaders = 0x4
	flagPadded     = 0x8
	flagPriority   = 0x20

	hpackMaxTable = 64 << 10 // accept any table size update the encoder sends
)

// Wire event kinds.
const (
	wireHdr    uint8 = iota + 1 // tx: a piece of a HEADERS/CONTINUATION payload, in Record.WireBuf
	wireReqEnd                  // tx: the request's END_STREAM DATA frame ended in this Write
	wireReqRST                  // tx: pfcpiface reset the stream (call cancelled)
	wireRspEnd                  // rx: the response's END_STREAM frame ended in this Read
	wireRspRST                  // rx: bessd reset the stream
)

type wireEvent struct {
	Stream   uint32
	Kind     uint8
	Type     uint8  // frame type
	Flags    uint8  // frame flags
	Last     bool   // wireHdr: this piece ends the frame
	Off, Len uint16 // wireHdr: the piece in Record.WireBuf
}

var connSeq atomic.Uint64

// Dial is the gRPC context dialer for the connection to bessd; install it
// only when Enabled. It dials like grpc-go's default dialer
// (internal/tcp_keepalive_unix.go: SO_KEEPALIVE on, OS keepalive timers) and
// wraps the *net.TCPConn.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{
		KeepAlive: -1,
		Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_KEEPALIVE, 1)
			})
		},
	}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return c, nil
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return c, nil
	}
	w := &wireConn{TCPConn: tc, raw: raw, id: connSeq.Add(1)}
	w.tx.skip = clientPrefaceLen
	w.doRead = w.readFD
	return w, nil
}

// wireConn is the wrapped connection. tx is touched only by the writing
// goroutine, rx and the rd* fields only by the reading one.
type wireConn struct {
	*net.TCPConn
	raw syscall.RawConn
	id  uint64

	tx wireScan
	rx wireScan

	// ReadOnReady state, as in grpc-go's readyreader.nonBlockingReader.
	doRead func(fd uintptr) bool
	rdPool mem.BufferPool
	rdSize int
	rdBuf  *[]byte
	rdN    int
	rdErr  error
}

func (c *wireConn) Write(b []byte) (int, error) {
	n, err := c.TCPConn.Write(b)
	if n > 0 {
		c.tx.scan(c.id, true, b[:n], time.Now().UnixNano())
	}
	return n, err
}

// ReadOnReady has the method set of grpc-go's readyreader.Reader, which
// readyreader.NewNonBlocking asserts before anything else, so grpc-go keeps
// its default read path (GRPC_GO_EXPERIMENTAL_HTTP_FRAMER_READ_BUFFER_POOLING)
// on this connection instead of falling back to bufio. The body is
// nonBlockingReader.ReadOnReady (internal/transport/readyreader/ready_reader.go
// of the grpc-go in go.mod) plus the scan.
func (c *wireConn) ReadOnReady(bufSize int, pool mem.BufferPool) (*[]byte, int, error) {
	c.rdPool, c.rdSize = pool, bufSize
	err := c.raw.Read(c.doRead)
	at := time.Now().UnixNano()

	buf, n, readErr := c.rdBuf, c.rdN, c.rdErr
	c.rdPool, c.rdBuf, c.rdN, c.rdErr = nil, nil, 0, nil

	if err != nil {
		if buf != nil {
			pool.Put(buf)
		}
		return nil, 0, err
	}
	if readErr != nil {
		// buffer is already released in readFD.
		return nil, 0, readErr
	}
	if n == 0 {
		// syscall.Read reports a graceful close as 0 bytes; io.Reader wants EOF.
		pool.Put(buf)
		return nil, 0, io.EOF
	}
	c.rx.scan(c.id, false, (*buf)[:n], at)
	return buf, n, nil
}

func (c *wireConn) readFD(fd uintptr) bool {
	c.rdBuf = c.rdPool.Get(c.rdSize)
	c.rdN, c.rdErr = syscall.Read(int(fd), *c.rdBuf)
	if c.rdErr != nil {
		c.rdPool.Put(c.rdBuf)
		c.rdBuf = nil
	}
	return c.rdErr != syscall.EAGAIN && c.rdErr != syscall.EWOULDBLOCK
}

// Read is used only if grpc-go's ReadOnReady path is turned off.
func (c *wireConn) Read(b []byte) (int, error) {
	n, err := c.TCPConn.Read(b)
	if n > 0 {
		c.rx.scan(c.id, false, b[:n], time.Now().UnixNano())
	}
	return n, err
}

// wireScan follows the HTTP/2 frames of one direction across Write/Read calls.
type wireScan struct {
	skip   int // client preface bytes still to pass (tx)
	hdr    [9]byte
	hdrN   int    // bytes of hdr collected so far
	left   uint32 // payload bytes of the current frame still to come
	typ    uint8
	flags  uint8
	stream uint32
}

// scan walks p (bytes just written, tx, or read, !tx, at time at) and queues
// the events in it: at most one Record unless it holds more events or header
// bytes than one Record takes.
func (s *wireScan) scan(connID uint64, tx bool, p []byte, at int64) {
	r := Record{Kind: KindWire, ConnID: connID, WireAt: at}
	for len(p) > 0 {
		if s.skip > 0 {
			k := min(s.skip, len(p))
			s.skip -= k
			p = p[k:]
			continue
		}
		if s.hdrN < len(s.hdr) {
			k := copy(s.hdr[s.hdrN:], p)
			s.hdrN += k
			p = p[k:]
			if s.hdrN < len(s.hdr) {
				break
			}
			s.left = uint32(s.hdr[0])<<16 | uint32(s.hdr[1])<<8 | uint32(s.hdr[2])
			s.typ, s.flags = s.hdr[3], s.hdr[4]
			s.stream = binary.BigEndian.Uint32(s.hdr[5:]) & 0x7fffffff
			if s.left == 0 {
				if tx && (s.typ == frameHeaders || s.typ == frameContinuation) {
					r.addHdr(s, nil, true)
				}
				s.frameDone(&r, tx)
			}
			continue
		}
		k := len(p)
		if uint32(k) > s.left {
			k = int(s.left)
		}
		last := uint32(k) == s.left
		if tx && (s.typ == frameHeaders || s.typ == frameContinuation) {
			r.addHdr(s, p[:k], last)
		}
		s.left -= uint32(k)
		p = p[k:]
		if last {
			s.frameDone(&r, tx)
		}
	}
	if r.NEv > 0 {
		Log(r)
	}
}

// frameDone is called when the last byte of the current frame has been seen.
func (s *wireScan) frameDone(r *Record, tx bool) {
	s.hdrN = 0
	if s.stream == 0 {
		return
	}
	e := wireEvent{Stream: s.stream, Type: s.typ, Flags: s.flags}
	switch {
	case tx && s.typ == frameData && s.flags&flagEndStream != 0:
		e.Kind = wireReqEnd
	case tx && s.typ == frameRSTStream:
		e.Kind = wireReqRST
	case !tx && (s.typ == frameHeaders || s.typ == frameData) && s.flags&flagEndStream != 0:
		e.Kind = wireRspEnd
	case !tx && s.typ == frameRSTStream:
		e.Kind = wireRspRST
	default:
		return
	}
	if int(r.NEv) == wireMaxEvents {
		r.wireFlush()
	}
	r.Ev[r.NEv] = e
	r.NEv++
}

// addHdr copies a piece of a HEADERS/CONTINUATION payload into r, splitting it
// over several Records if needed (the writer goroutine glues them back).
func (r *Record) addHdr(s *wireScan, b []byte, last bool) {
	for {
		if int(r.NEv) == wireMaxEvents || (int(r.WireN) == wireBufSize && len(b) > 0) {
			r.wireFlush()
		}
		k := copy(r.WireBuf[r.WireN:], b)
		r.Ev[r.NEv] = wireEvent{
			Stream: s.stream, Kind: wireHdr, Type: s.typ, Flags: s.flags,
			Last: last && k == len(b), Off: r.WireN, Len: uint16(k),
		}
		r.NEv++
		r.WireN += uint16(k)
		b = b[k:]
		if len(b) == 0 {
			return
		}
	}
}

func (r *Record) wireFlush() {
	Log(*r)
	r.NEv, r.WireN = 0, 0
}

// ---- writer goroutine side ----

// wireConnState is the decoding state of one connection.
type wireConnState struct {
	dec         *hpack.Decoder
	frame       []byte // payload of the HEADERS/CONTINUATION frame being collected
	block       []byte // header block being assembled until END_HEADERS
	blockStream uint32
	rpcID       uint64 // x-ty-rpc-id of the block being decoded
	gotID       bool
	broken      bool // an HPACK error: nothing after it can be decoded
	streams     map[uint32]*wireStream
}

type wireStream struct {
	rpcID     uint64
	haveID    bool
	reqArrive int64
	rspArrive int64
	end       string // trailers | data | rst | cancel; "" = response end not seen yet
}

var wireConns = map[uint64]*wireConnState{} // writer goroutine only

func newWireConnState() *wireConnState {
	cs := &wireConnState{streams: map[uint32]*wireStream{}}
	cs.dec = hpack.NewDecoder(4096, func(f hpack.HeaderField) {
		if f.Name != RPCIDKey {
			return
		}
		if v, err := strconv.ParseUint(f.Value, 10, 64); err == nil {
			cs.rpcID, cs.gotID = v, true
		}
	})
	cs.dec.SetAllowedMaxDynamicTableSize(hpackMaxTable)
	return cs
}

func (cs *wireConnState) stream(id uint32) *wireStream {
	st := cs.streams[id]
	if st == nil {
		st = &wireStream{}
		cs.streams[id] = st
	}
	return st
}

// appendWire applies the events of one KindWire Record and appends a wire
// line for every stream that is now complete. The two directions are
// separate producers, so a stream's response end may come before its
// request events.
func appendWire(b []byte, r *Record) []byte {
	cs := wireConns[r.ConnID]
	if cs == nil {
		cs = newWireConnState()
		wireConns[r.ConnID] = cs
	}
	if cs.broken {
		return b
	}
	for i := 0; i < int(r.NEv); i++ {
		e := &r.Ev[i]
		switch e.Kind {
		case wireHdr:
			cs.frame = append(cs.frame, r.WireBuf[e.Off:e.Off+e.Len]...)
			if !e.Last {
				continue
			}
			if !cs.headerFrame(e) {
				cs.broken = true
				b = append(b, `{"nf":"`...)
				b = append(b, srcNF...)
				b = append(b, `","event":"hpack_error","conn_id":`...)
				b = strconv.AppendUint(b, r.ConnID, 10)
				return append(b, "}\n"...)
			}
			if e.Flags&flagEndHeaders == 0 {
				continue
			}
			e = &wireEvent{Stream: cs.blockStream}
		case wireReqEnd:
			cs.stream(e.Stream).reqArrive = r.WireAt
		case wireReqRST:
			cs.stream(e.Stream).end = "cancel"
		case wireRspEnd:
			st := cs.stream(e.Stream)
			st.rspArrive, st.end = r.WireAt, "trailers"
			if e.Type == frameData {
				st.end = "data"
			}
		case wireRspRST:
			st := cs.stream(e.Stream)
			st.rspArrive, st.end = r.WireAt, "rst"
		}
		b = cs.appendDone(b, r.ConnID, e.Stream)
	}
	return b
}

// headerFrame takes the HEADERS/CONTINUATION frame collected in cs.frame and,
// at END_HEADERS, decodes the header block. false = HPACK error.
func (cs *wireConnState) headerFrame(e *wireEvent) bool {
	p := cs.frame
	if e.Type == frameHeaders {
		if e.Flags&flagPadded != 0 {
			if len(p) < 1 || int(p[0]) > len(p)-1 {
				return false
			}
			p = p[1 : len(p)-int(p[0])]
		}
		if e.Flags&flagPriority != 0 {
			if len(p) < 5 {
				return false
			}
			p = p[5:]
		}
		cs.block = append(cs.block[:0], p...)
		cs.blockStream = e.Stream
	} else {
		cs.block = append(cs.block, p...)
	}
	cs.frame = cs.frame[:0]
	if e.Flags&flagEndHeaders == 0 {
		return true
	}
	cs.rpcID, cs.gotID = 0, false
	if _, err := cs.dec.Write(cs.block); err != nil {
		return false
	}
	if err := cs.dec.Close(); err != nil {
		return false
	}
	if cs.gotID {
		st := cs.stream(cs.blockStream)
		st.rpcID, st.haveID = cs.rpcID, true
	}
	return true
}

// appendDone writes the wire line of stream id if it is complete and forgets it.
func (cs *wireConnState) appendDone(b []byte, connID uint64, id uint32) []byte {
	st := cs.streams[id]
	if st == nil || !st.haveID {
		return b
	}
	switch {
	case st.end == "cancel", st.end == "rst" && st.rspArrive != 0:
	case st.end != "" && st.reqArrive != 0 && st.rspArrive != 0:
	default:
		return b
	}
	delete(cs.streams, id)
	b = append(b, `{"nf":"`...)
	b = append(b, srcNF...)
	b = append(b, `","kind":"wire","rpc_id":`...)
	b = strconv.AppendUint(b, st.rpcID, 10)
	b = append(b, `,"conn_id":`...)
	b = strconv.AppendUint(b, connID, 10)
	b = append(b, `,"stream_id":`...)
	b = strconv.AppendUint(b, uint64(id), 10)
	b = appendTime(b, "req_arrive", st.reqArrive)
	b = appendTime(b, "rsp_arrive", st.rspArrive)
	b = appendStr(b, "rsp_end", st.end)
	return append(b, "}\n"...)
}
