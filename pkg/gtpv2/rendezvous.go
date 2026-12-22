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
	// maxRetained caps each of the buffered replies and the unclaimed
	// dispatch records, whatever the retention, so a peer flooding replies
	// cannot grow memory.
	maxRetained = 4096
	// pruneInterval rate-limits the full scan for expired items.
	pruneInterval = time.Second
)

// candidate is a reply that arrived before anyone waited for it. Until the
// wait starts the expected peer may be unknown, so one candidate per sender
// is kept.
type candidate struct {
	msg       message.Message
	from      net.Addr
	arrivedAt time.Time
}

// waiter is a pending wait. It owns the request's dispatch record, so the cap
// on unclaimed records can never drop it.
type waiter struct {
	ch        chan struct{}
	sent      sentRecord
	msg       message.Message
	arrivedAt time.Time
	delivered bool
}

// slot is the rendezvous point for one (msgType, seq): either a waiter, or
// replies buffered for a wait that has not started yet.
type slot struct {
	waiter     *waiter
	candidates []candidate
}

// sentRecord remembers where and when a request went, so its reply can be
// checked against the peer and timed from dispatch.
type sentRecord struct {
	to net.Addr
	at time.Time
	// sess is the session a Create Session Request registered, if any, so
	// its response updates that session and no other.
	sess *gtpv2.Session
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
	mu sync.Mutex
	// slots is indexed by sequence first, so a send only visits the slots of
	// the sequence it reuses.
	slots     map[uint32]map[uint8]*slot
	buffered  int
	sent      map[uint32]sentRecord
	retention time.Duration
	lastPrune time.Time
	done      chan struct{}
	closed    bool
	closeErr  error
}

func newResponseBox() *responseBox {
	return &responseBox{
		slots:     make(map[uint32]map[uint8]*slot),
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

// matchesPeer reports whether a reply from `from` may answer a request sent
// as rec. Without a destination or a sender there is nothing to check.
func matchesPeer(rec sentRecord, from net.Addr) bool {
	return rec.to == nil || from == nil || sameAddr(rec.to, from)
}

func (b *responseBox) slotLocked(key sessionKey, create bool) *slot {
	bySeq := b.slots[key.Sequence]
	if bySeq == nil {
		if !create {
			return nil
		}
		bySeq = make(map[uint8]*slot)
		b.slots[key.Sequence] = bySeq
	}
	sl := bySeq[key.MessageType]
	if sl == nil && create {
		sl = &slot{}
		bySeq[key.MessageType] = sl
	}
	return sl
}

func (b *responseBox) dropSlotLocked(key sessionKey) {
	bySeq := b.slots[key.Sequence]
	if sl := bySeq[key.MessageType]; sl != nil {
		b.buffered -= len(sl.candidates)
	}
	delete(bySeq, key.MessageType)
	if len(bySeq) == 0 {
		delete(b.slots, key.Sequence)
	}
}

// deliver hands msg to the waiter for its key, or buffers it. Replies from a
// peer other than the request's destination are dropped, as are duplicates
// of a reply already buffered from the same sender or handed to a waiter.
func (b *responseBox) deliver(msgType uint8, from net.Addr, msg message.Message) {
	now := time.Now()
	key := sessionKey{MessageType: msgType, Sequence: msg.Sequence()}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if sl := b.slotLocked(key, false); sl != nil && sl.waiter != nil {
		w := sl.waiter
		if w.delivered || !matchesPeer(w.sent, from) {
			return
		}
		w.msg, w.arrivedAt, w.delivered = msg, now, true
		close(w.ch)
		return
	}
	if rec, ok := b.sent[key.Sequence]; ok && !matchesPeer(rec, from) {
		return
	}
	b.pruneLocked(now)
	sl := b.slotLocked(key, true)
	for _, c := range sl.candidates {
		if from == nil || c.from == nil || sameAddr(c.from, from) {
			return
		}
	}
	if b.buffered >= maxRetained {
		b.evictOldestCandidateLocked()
	}
	sl.candidates = append(sl.candidates, candidate{msg: msg, from: from, arrivedAt: now})
	b.buffered++
}

func (b *responseBox) wait(ctx context.Context, msgType uint8, seq uint32) (message.Message, error) {
	r, err := b.await(ctx, msgType, seq)
	return r.msg, err
}

// await waits for the reply to (msgType, seq). It claims the request's
// dispatch record and returns it with the reply.
func (b *responseBox) await(ctx context.Context, msgType uint8, seq uint32) (reply, error) {
	if b == nil {
		return reply{}, errNotConnected
	}
	key := sessionKey{MessageType: msgType, Sequence: seq}
	b.mu.Lock()
	if b.closed {
		err := b.closeErr
		b.mu.Unlock()
		return reply{}, err
	}
	sl := b.slotLocked(key, true)
	if sl.waiter != nil {
		b.mu.Unlock()
		return reply{}, errDuplicateAwait
	}
	rec := b.sent[seq]
	delete(b.sent, seq)
	for _, c := range sl.candidates {
		if matchesPeer(rec, c.from) {
			b.dropSlotLocked(key)
			b.mu.Unlock()
			return reply{msg: c.msg, arrivedAt: c.arrivedAt, sent: rec}, nil
		}
	}
	// What is left came from other peers.
	b.buffered -= len(sl.candidates)
	sl.candidates = nil
	w := &waiter{ch: make(chan struct{}), sent: rec}
	sl.waiter = w
	b.mu.Unlock()

	var err error
	select {
	case <-w.ch:
	case <-b.done:
	case <-ctx.Done():
		err = ctx.Err()
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if cur := b.slotLocked(key, false); cur != nil && cur.waiter == w {
		b.dropSlotLocked(key)
	}
	r := reply{sent: w.sent}
	// A delivery that raced with cancellation or close still wins.
	if w.delivered {
		r.msg, r.arrivedAt = w.msg, w.arrivedAt
		return r, nil
	}
	if err == nil {
		err = b.closeErr
	}
	return r, err
}

// markSent records that the request with seq went to `to`, dispatched at
// `at`. at must be taken before the write: replies buffered for seq that
// arrived earlier answer a previous use of the sequence and are discarded.
func (b *responseBox) markSent(seq uint32, to net.Addr, at time.Time) {
	b.markSentRecord(seq, sentRecord{to: to, at: at})
}

func (b *responseBox) markSentRecord(seq uint32, rec sentRecord) {
	at := rec.at
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	for mt, sl := range b.slots[seq] {
		kept := sl.candidates[:0]
		for _, c := range sl.candidates {
			if c.arrivedAt.Before(at) {
				b.buffered--
				continue
			}
			kept = append(kept, c)
		}
		sl.candidates = kept
		if sl.waiter == nil && len(kept) == 0 {
			b.dropSlotLocked(sessionKey{MessageType: mt, Sequence: seq})
		}
	}
	b.pruneLocked(at)
	if _, ok := b.sent[seq]; !ok && len(b.sent) >= maxRetained {
		b.evictOldestSentLocked()
	}
	b.sent[seq] = rec
}

// pruneLocked drops buffered replies and unclaimed dispatch records older
// than the retention.
func (b *responseBox) pruneLocked(now time.Time) {
	if now.Sub(b.lastPrune) < pruneInterval {
		return
	}
	b.lastPrune = now
	cutoff := now.Add(-b.retention)
	for seq, bySeq := range b.slots {
		for mt, sl := range bySeq {
			kept := sl.candidates[:0]
			for _, c := range sl.candidates {
				if c.arrivedAt.Before(cutoff) {
					b.buffered--
					continue
				}
				kept = append(kept, c)
			}
			sl.candidates = kept
			if sl.waiter == nil && len(kept) == 0 {
				b.dropSlotLocked(sessionKey{MessageType: mt, Sequence: seq})
			}
		}
	}
	for seq, rec := range b.sent {
		if rec.at.Before(cutoff) {
			delete(b.sent, seq)
		}
	}
}

func (b *responseBox) evictOldestCandidateLocked() {
	var (
		oldestKey sessionKey
		oldestIdx int
		oldestAt  time.Time
		found     bool
	)
	for seq, bySeq := range b.slots {
		for mt, sl := range bySeq {
			for i, c := range sl.candidates {
				if !found || c.arrivedAt.Before(oldestAt) {
					oldestKey, oldestIdx, oldestAt, found = sessionKey{MessageType: mt, Sequence: seq}, i, c.arrivedAt, true
				}
			}
		}
	}
	if !found {
		return
	}
	sl := b.slotLocked(oldestKey, false)
	sl.candidates = append(sl.candidates[:oldestIdx], sl.candidates[oldestIdx+1:]...)
	b.buffered--
	if sl.waiter == nil && len(sl.candidates) == 0 {
		b.dropSlotLocked(oldestKey)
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

// close fails every pending and future wait with errConnClosed.
func (b *responseBox) close() {
	b.fail(errConnClosed)
}

// fail fails every pending and future wait with err.
func (b *responseBox) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	b.closeErr = err
	close(b.done)
	b.slots = nil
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
