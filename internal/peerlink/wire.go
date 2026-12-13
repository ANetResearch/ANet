package peerlink

// wire.go: the peer link protocol on one bidirectional stream (4.1.7, vectors LINK-1), for the
// responder (serveStream) and the initiator (deliverStream). The framing and the strict decoding
// of LinkDeliver and LinkAnswer are ANetCore's (peerwire); this file adds the order of the checks,
// the limits and the timeouts.
//
// Responder order, for every stream:
//
//  1. a stream slot of the remote endpoint (StreamsPerEndpoint, shared by its connections), else
//     busy before the header is read;
//  2. the header within HeaderTimeout, decoded strictly, else bad without reading the body;
//  3. AdmittedPair(from, to), else unknown_to without reading the body (STOP_SENDING). The two
//     cases "to is not a running hosted identity" and "to does not admit from" are one call of the
//     node's AdmittedPair and therefore one code path: same code, no reason, same timing, the
//     body never read (SR-3);
//  4. only now (rev 3) the node's and the identity's stream slots, the pair's token bucket and the
//     byte budgets, else busy without reading the body (the node slot moved here from step 1 so
//     that the contacts of one identity cannot hold every node slot before the header, H-1);
//  5. the body within BodyBase + size / BodyRate, spooled to the identity's data directory above
//     SpoolAbove, followed by the end of the stream, else bad;
//  6. the identity's receive pipeline within DecisionTimeout: ack (with the dack it made) or nack.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ANetResearch/ANetCore/peerwire"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// stream is one bidirectional QUIC stream as the protocol uses it (iroh.Stream, memStream).
type stream interface {
	io.Reader
	io.Writer
	// CloseWrite ends the send direction (FIN).
	CloseWrite() error
	// CancelRead asks the peer to stop sending (STOP_SENDING).
	CancelRead(code uint64)
	// CancelWrite abandons the send direction (RESET_STREAM).
	CancelWrite(code uint64)
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
}

// Reasons of answers (key 3): sentences for logs that say nothing about the node's identities.
const (
	reasonLater = "later"
	reasonBusy  = "busy"
	reasonBad   = "malformed"
)

// answerWriteTimeout bounds the write of an answer.
const answerWriteTimeout = 5 * time.Second

// stopCode is the application code of STOP_SENDING and RESET_STREAM frames.
const stopCode = 0

// responder is the receiving side of the protocol, shared by every connection of a stack.
type responder struct {
	ctx context.Context // the node layer's context (owner nodeOwner)
	cfg func() *Config  // the running configuration; nil before Start
	lim *limits
	ctr *counters
	now func() time.Time
}

// serveStream answers one stream from the authenticated remote endpoint from. It returns when the
// answer is written or the stream failed.
func (r *responder) serveStream(s stream, from EndpointID) {
	cfg := r.cfg()
	if cfg == nil || cfg.AdmittedPair == nil || cfg.Inbound == nil {
		r.refuse(s, peerwire.CodeBusy, reasonBusy)
		return
	}
	// 1. The endpoint's slots, the only limit that does not depend on to.
	if !r.lim.endpointSlot(from) {
		r.refuse(s, peerwire.CodeBusy, reasonBusy)
		return
	}
	defer r.lim.releaseEndpointSlot(from)

	// 2. The header.
	_ = s.SetReadDeadline(r.now().Add(HeaderTimeout))
	d, err := peerwire.ReadDeliver(s)
	if err != nil {
		r.refuse(s, peerwire.CodeBad, reasonBad)
		return
	}

	// 3. Admission of the pair, one call for both refusals (SR-3).
	if !cfg.AdmittedPair(from, d.To) {
		r.ctr.inc(CtrInboundUnknownTo)
		r.refuse(s, peerwire.CodeUnknownTo, "")
		return
	}

	// 4. Limits charged to an admitted pair only; the body's bytes as they arrive.
	adm, ok := r.lim.admitted(from, d.To, d.Size, r.now())
	if !ok {
		r.refuse(s, peerwire.CodeBusy, reasonBusy)
		return
	}
	defer adm.release()

	// 5. The body.
	_ = s.SetReadDeadline(r.now().Add(BodyBase + time.Duration(d.Size/BodyRate)*time.Second))
	env, err := r.readBody(cfg, chargedReader{s, adm}, d)
	if err != nil {
		if errors.Is(err, errNoSpool) || errors.Is(err, errBudget) {
			r.refuse(s, peerwire.CodeBusy, reasonBusy)
			return
		}
		r.ctr.inc(CtrInboundBad)
		r.answer(s, &peerwire.LinkAnswer{Code: peerwire.CodeBad, Reason: reasonBad})
		return
	}

	// 6. The decision.
	dctx, cancel := context.WithTimeout(r.ctx, DecisionTimeout)
	dack, err := cfg.Inbound(dctx, from, d.To, env)
	cancel()
	clear(env)
	if err != nil {
		r.answer(s, &peerwire.LinkAnswer{Code: peerwire.CodeNack, Reason: reasonLater})
		return
	}
	a := &peerwire.LinkAnswer{Code: peerwire.CodeAck}
	if len(dack) == peerwire.DAckLen {
		a.DAck = dack
	}
	r.answer(s, a)
}

// bodyChunk bounds the memory a body takes before its bytes arrive.
const bodyChunk = 64 << 10

// errNoSpool: a body above SpoolAbove for an identity without a spool directory.
var errNoSpool = errors.New("peerlink: no spool directory for a large body")

// readBody reads exactly d.Size envelope bytes and the end of the stream. A body above SpoolAbove
// goes through a file in the identity's spool directory (mode 0600 in a 0700 directory), deleted
// before readBody returns.
//
// Memory follows the bytes received, not the declared size: the buffer starts at bodyChunk at most
// and grows as bytes arrive (review R-3).
func (r *responder) readBody(cfg *Config, s io.Reader, d *peerwire.LinkDeliver) ([]byte, error) {
	if d.Size <= SpoolAbove {
		var buf bytes.Buffer
		buf.Grow(int(min(d.Size, bodyChunk)))
		if err := peerwire.CopyEnvelope(&buf, s, d.Size); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	dir := ""
	if cfg.SpoolDir != nil {
		dir = cfg.SpoolDir(d.To)
	}
	if dir == "" {
		return nil, errNoSpool
	}
	dir = filepath.Join(dir, filepath.FromSlash(nodesvc.PeerSpoolDir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errNoSpool
	}
	_ = os.Chmod(dir, 0o700)
	f, err := os.CreateTemp(dir, nodesvc.PeerSpoolPrefix+"*")
	if err != nil {
		return nil, errNoSpool
	}
	name := f.Name()
	defer os.Remove(name)
	defer f.Close()
	_ = f.Chmod(0o600)
	r.ctr.inc(CtrInboundSpooled)
	if err := peerwire.CopyEnvelope(f, s, d.Size); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	env := make([]byte, d.Size)
	if _, err := io.ReadFull(f, env); err != nil {
		return nil, err
	}
	return env, nil
}

// refuse answers code before the body is read: STOP_SENDING, then the answer and FIN.
func (r *responder) refuse(s stream, code uint64, reason string) {
	switch code {
	case peerwire.CodeBusy:
		r.ctr.inc(CtrInboundBusy)
	case peerwire.CodeBad:
		r.ctr.inc(CtrInboundBad)
	}
	s.CancelRead(stopCode)
	r.answer(s, &peerwire.LinkAnswer{Code: code, Reason: reason})
}

// answer writes the framed answer and FIN.
func (r *responder) answer(s stream, a *peerwire.LinkAnswer) {
	b, err := peerwire.AnswerFrame(a)
	if err != nil {
		s.CancelWrite(stopCode)
		return
	}
	_ = s.SetWriteDeadline(r.now().Add(answerWriteTimeout))
	if _, err := s.Write(b); err != nil {
		s.CancelWrite(stopCode)
		return
	}
	_ = s.CloseWrite()
}

// deliverTimeout is the initiator's whole-delivery deadline for size bytes (4.1.7).
func deliverTimeout(size int) time.Duration {
	d := DeliverBase + time.Duration(size/DeliverRate)*time.Second
	return min(d, DeliverMax)
}

// deliverStream sends one envelope to toAID on s and reads the answer. handed is true once any
// byte of the stream was accepted by the QUIC connection. A dack comes back only with ack; ack
// without one returns a nil dack and a nil error.
func deliverStream(ctx context.Context, s stream, toAID string, env []byte, now time.Time) (dack []byte, handed bool, err error) {
	hdr, err := peerwire.DeliverHeader(toAID, uint64(len(env)))
	if err != nil {
		s.CancelWrite(stopCode)
		s.CancelRead(stopCode)
		return nil, false, err
	}
	dl := now.Add(deliverTimeout(len(env)))
	if t, ok := ctx.Deadline(); ok && t.Before(dl) {
		dl = t
	}
	_ = s.SetWriteDeadline(dl)
	_ = s.SetReadDeadline(dl)
	stop := context.AfterFunc(ctx, func() {
		s.CancelWrite(stopCode)
		s.CancelRead(stopCode)
	})
	defer stop()
	n, werr := s.Write(hdr)
	handed = n > 0
	if werr == nil {
		// A responder that refuses before the body sends STOP_SENDING; the write then fails and
		// the answer is still read.
		if _, werr = s.Write(env); werr == nil {
			_ = s.CloseWrite()
		}
	}
	ans, rerr := peerwire.ReadAnswer(s)
	if rerr != nil {
		if errors.Is(rerr, peerwire.ErrAnswer) || errors.Is(rerr, peerwire.ErrTrailing) || errors.Is(rerr, peerwire.ErrFrame) {
			return nil, handed, ErrBadAnswer
		}
		if ctx.Err() != nil {
			return nil, handed, ctx.Err()
		}
		if werr != nil {
			return nil, handed, werr
		}
		return nil, handed, rerr
	}
	if ans.Code != peerwire.CodeAck {
		return nil, handed, &AnswerError{Code: ans.Code, Reason: ans.Reason}
	}
	if werr != nil {
		// An ack for an envelope that was not sent whole cannot be: the responder answers ack only
		// after the whole body and the end of the stream.
		return nil, handed, ErrBadAnswer
	}
	return ans.DAck, handed, nil
}

// answerCounter is the counter of an answer the initiator received.
func answerCounter(err error) string {
	if err == nil {
		return CtrAnswerAck
	}
	code, ok := AnswerCode(err)
	if !ok {
		return ""
	}
	switch code {
	case peerwire.CodeNack:
		return CtrAnswerNack
	case peerwire.CodeBusy:
		return CtrAnswerBusy
	case peerwire.CodeBad:
		return CtrAnswerBad
	case peerwire.CodeUnknownTo:
		return CtrAnswerUnknownTo
	}
	return ""
}
