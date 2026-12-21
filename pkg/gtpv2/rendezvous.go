package gtpv2

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/wmnsk/go-gtp/gtpv2"
	"github.com/wmnsk/go-gtp/gtpv2/message"
)

var (
	errConnClosed     = errors.New("gtpv2: connection closed while waiting for response")
	errDuplicateAwait = errors.New("gtpv2: another wait for the same message type and sequence is already pending")
)

type sessionKey struct {
	MessageType uint8
	Sequence    uint32
}

const (
	// minRetention keeps short client timeouts from discarding a reply the
	// script is about to collect.
	minRetention = 10 * time.Second
	// maxRetained caps each of the buffered replies and the dispatch records,
	// whatever the retention, so a peer flooding replies cannot grow memory.
	maxRetained = 4096
	// pruneInterval rate-limits the full scan for expired items.
	pruneInterval = time.Second
)

// pendingEntry is the rendezvous slot for one (msgType, seq). ch is nil when
// the response arrived before anyone waited for it.
type pendingEntry struct {
	msg       message.Message
	from      net.Addr
	arrivedAt time.Time
	ch        chan struct{}
	delivered bool
}

// sentRecord remembers where and when a request went, so its reply can be
// checked against the peer and timed from dispatch.
type sentRecord struct {
	to net.Addr
	at time.Time
}

// reply is what a successful wait hands back.
type reply struct {
	msg       message.Message
	arrivedAt time.Time
	// sent is the zero value when the request was not recorded with markSent.
	sent sentRecord
}

// responseBox correlates responses with waiters for a single gtpv2.Conn.
// Every Connect creates a new box and Close shuts it, so handlers bound to a
// previous connection can never satisfy waits on the next one.
type responseBox struct {
	mu        sync.Mutex
	entries   map[sessionKey]*pendingEntry
	buffered  int
	sent      map[uint32]sentRecord
	retention time.Duration
	lastPrune time.Time
	done      chan struct{}
	closed    bool
}

func newResponseBox() *responseBox {
	return &responseBox{
		entries:   make(map[sessionKey]*pendingEntry),
		sent:      make(map[uint32]sentRecord),
		retention: minRetention,
		done:      make(chan struct{}),
	}
}

// retentionFor is how long an unclaimed reply or dispatch record is kept for
// a client whose default wait is timeout.
func retentionFor(timeout time.Duration) time.Duration {
	return max(2*timeout, minRetention)
}

func (b *responseBox) setRetention(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.retention = d
}

func sameAddr(a, b net.Addr) bool {
	ua, okA := a.(*net.UDPAddr)
	ub, okB := b.(*net.UDPAddr)
	if okA && okB {
		return ua.IP.Equal(ub.IP) && ua.Port == ub.Port
	}
	return a.String() == b.String()
}

// fromExpectedPeer reports whether a reply from `from` may answer seq. Without
// a dispatch record or a sender there is nothing to check against.
func (b *responseBox) fromExpectedPeer(seq uint32, from net.Addr) bool {
	rec, ok := b.sent[seq]
	if !ok || rec.to == nil || from == nil {
		return true
	}
	return sameAddr(rec.to, from)
}

// deliver hands msg to the waiter for its key, or buffers it. Duplicates of a
// response that is still buffered or already handed to a waiter are dropped,
// as are replies from a peer other than the one the request was sent to.
func (b *responseBox) deliver(msgType uint8, from net.Addr, msg message.Message) {
	now := time.Now()
	key := sessionKey{MessageType: msgType, Sequence: msg.Sequence()}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || !b.fromExpectedPeer(key.Sequence, from) {
		return
	}
	e, ok := b.entries[key]
	if !ok {
		b.pruneLocked(now)
		if b.buffered >= maxRetained {
			b.evictOldestBufferedLocked()
		}
		b.entries[key] = &pendingEntry{msg: msg, from: from, arrivedAt: now}
		b.buffered++
		return
	}
	if e.ch == nil || e.delivered {
		return
	}
	e.msg, e.from, e.arrivedAt = msg, from, now
	e.delivered = true
	close(e.ch)
}

func (b *responseBox) wait(ctx context.Context, msgType uint8, seq uint32) (message.Message, error) {
	r, err := b.await(ctx, msgType, seq)
	return r.msg, err
}

// await waits for the reply to (msgType, seq) and consumes the request's
// dispatch record, which is returned with the reply.
func (b *responseBox) await(ctx context.Context, msgType uint8, seq uint32) (reply, error) {
	if b == nil {
		return reply{}, errNotConnected
	}
	key := sessionKey{MessageType: msgType, Sequence: seq}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return reply{}, errConnClosed
	}
	if e, ok := b.entries[key]; ok {
		if e.ch != nil {
			b.mu.Unlock()
			return reply{}, errDuplicateAwait
		}
		delete(b.entries, key)
		b.buffered--
		// The reply may have been buffered before markSent recorded the peer.
		if b.fromExpectedPeer(seq, e.from) {
			r := reply{msg: e.msg, arrivedAt: e.arrivedAt, sent: b.takeSentLocked(seq)}
			b.mu.Unlock()
			return r, nil
		}
	}
	e := &pendingEntry{ch: make(chan struct{})}
	b.entries[key] = e
	b.mu.Unlock()

	var err error
	select {
	case <-e.ch:
	case <-b.done:
		err = errConnClosed
	case <-ctx.Done():
		err = ctx.Err()
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries[key] == e {
		delete(b.entries, key)
	}
	r := reply{sent: b.takeSentLocked(seq)}
	// A delivery that raced with cancellation still wins.
	if e.delivered {
		r.msg, r.arrivedAt = e.msg, e.arrivedAt
		return r, nil
	}
	return r, err
}

// markSent records that the request with seq went to `to`, dispatched at
// `at`. at must be taken before the write: replies buffered for seq that
// arrived earlier answer a previous use of the sequence and are discarded.
func (b *responseBox) markSent(seq uint32, to net.Addr, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.buffered > 0 {
		for k, e := range b.entries {
			if k.Sequence == seq && e.ch == nil && e.arrivedAt.Before(at) {
				delete(b.entries, k)
				b.buffered--
			}
		}
	}
	b.pruneLocked(at)
	if _, ok := b.sent[seq]; !ok && len(b.sent) >= maxRetained {
		b.evictOldestSentLocked()
	}
	b.sent[seq] = sentRecord{to: to, at: at}
}

func (b *responseBox) takeSentLocked(seq uint32) sentRecord {
	if b.sent == nil {
		return sentRecord{}
	}
	rec := b.sent[seq]
	delete(b.sent, seq)
	return rec
}

// pruneLocked drops buffered replies and dispatch records older than the
// retention. Dispatch records with a pending waiter are kept: a wait may be
// longer than the retention.
func (b *responseBox) pruneLocked(now time.Time) {
	if now.Sub(b.lastPrune) < pruneInterval {
		return
	}
	b.lastPrune = now
	cutoff := now.Add(-b.retention)
	waiting := make(map[uint32]struct{})
	for k, e := range b.entries {
		switch {
		case e.ch != nil:
			waiting[k.Sequence] = struct{}{}
		case e.arrivedAt.Before(cutoff):
			delete(b.entries, k)
			b.buffered--
		}
	}
	for seq, rec := range b.sent {
		if _, ok := waiting[seq]; !ok && rec.at.Before(cutoff) {
			delete(b.sent, seq)
		}
	}
}

func (b *responseBox) evictOldestBufferedLocked() {
	var oldest sessionKey
	var oldestAt time.Time
	found := false
	for k, e := range b.entries {
		if e.ch == nil && (!found || e.arrivedAt.Before(oldestAt)) {
			oldest, oldestAt, found = k, e.arrivedAt, true
		}
	}
	if found {
		delete(b.entries, oldest)
		b.buffered--
	}
}

func (b *responseBox) evictOldestSentLocked() {
	var oldest uint32
	var oldestAt time.Time
	found := false
	for seq, rec := range b.sent {
		if !found || rec.at.Before(oldestAt) {
			oldest, oldestAt, found = seq, rec.at, true
		}
	}
	if found {
		delete(b.sent, oldest)
	}
}

func (b *responseBox) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	close(b.done)
	b.entries = nil
	b.buffered = 0
	b.sent = nil
}

// GetMessage waits for a GTPv2 response matching (msgType, seq) and asserts its
// concrete type.
func GetMessage[PT *T, T any](ctx context.Context, box *responseBox, msgType uint8, seq uint32) (PT, error) {
	msg, err := box.wait(ctx, msgType, seq)
	if err != nil {
		return PT(nil), err
	}
	typed, ok := msg.(PT)
	if !ok {
		return PT(nil), fmt.Errorf("gtpv2: unexpected message type %T for seq=%d", msg, seq)
	}
	return typed, nil
}

func storeMessageHandler(box *responseBox, msgType uint8) gtpv2.HandlerFunc {
	return func(_ *gtpv2.Conn, from net.Addr, msg message.Message) error {
		box.deliver(msgType, from, msg)
		return nil
	}
}

// responseMsgTypes are captured from the moment the connection starts serving,
// so a reply cannot arrive before its handler exists. Request types are left
// to go-gtp's defaults (e.g. automatic Echo Response).
var responseMsgTypes = []uint8{
	message.MsgTypeEchoResponse,
	message.MsgTypeAlertMMEAcknowledge,
	message.MsgTypeBearerResourceFailureIndication,
	message.MsgTypeChangeNotificationResponse,
	message.MsgTypeContextAcknowledge,
	message.MsgTypeContextResponse,
	message.MsgTypeCreateBearerResponse,
	message.MsgTypeCreateForwardingTunnelResponse,
	message.MsgTypeCreateIndirectDataForwardingTunnelResponse,
	message.MsgTypeCreateSessionResponse,
	message.MsgTypeDeleteBearerFailureIndication,
	message.MsgTypeDeleteBearerResponse,
	message.MsgTypeDeleteIndirectDataForwardingTunnelResponse,
	message.MsgTypeDeletePDNConnectionSetResponse,
	message.MsgTypeDeleteSessionResponse,
	message.MsgTypeDetachAcknowledge,
	message.MsgTypeDirectTransferResponse,
	message.MsgTypeDownlinkDataNotificationAcknowledge,
	message.MsgTypeDownlinkDataNotificationFailureIndication,
	message.MsgTypeForwardAccessContextAcknowledge,
	message.MsgTypeForwardRelocationCompleteAcknowledge,
	message.MsgTypeForwardRelocationResponse,
	message.MsgTypeIdentificationResponse,
	message.MsgTypeMBMSSessionStartResponse,
	message.MsgTypeMBMSSessionStopResponse,
	message.MsgTypeMBMSSessionUpdateResponse,
	message.MsgTypeModifyAccessBearersResponse,
	message.MsgTypeModifyBearerFailureIndication,
	message.MsgTypeModifyBearerResponse,
	message.MsgTypeNotificationResponse,
	message.MsgTypePGWDownlinkTriggeringAcknowledge,
	message.MsgTypePGWRestartNotificationAcknowledge,
	message.MsgTypeReleaseAccessBearersResponse,
	message.MsgTypeRelocationCancelResponse,
	message.MsgTypeRemoteUEReportAcknowledge,
	message.MsgTypeResumeAcknowledge,
	message.MsgTypeSRVCCCsToPsCancelAcknowledge,
	message.MsgTypeSRVCCCsToPsCompleteAcknowledge,
	message.MsgTypeSRVCCCsToPsResponse,
	message.MsgTypeSRVCCPsToCsCancelAcknowledge,
	message.MsgTypeSRVCCPsToCsCompleteAcknowledge,
	message.MsgTypeSRVCCPsToCsResponse,
	message.MsgTypeSuspendAcknowledge,
	message.MsgTypeUEActivityAcknowledge,
	message.MsgTypeUERegistrationQueryResponse,
	message.MsgTypeUpdateBearerResponse,
	message.MsgTypeUpdatePDNConnectionSetResponse,
}

func isPreregistered(msgType uint8) bool {
	return slices.Contains(responseMsgTypes, msgType)
}

func setHandlers(conn *gtpv2.Conn, box *responseBox) {
	for _, mt := range responseMsgTypes {
		conn.AddHandler(mt, storeMessageHandler(box, mt))
	}
}
