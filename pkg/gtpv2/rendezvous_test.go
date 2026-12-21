package gtpv2

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/wmnsk/go-gtp/gtpv2/ie"
	"github.com/wmnsk/go-gtp/gtpv2/message"
)

func waitAsync(box *responseBox, msgType uint8, seq uint32, timeout time.Duration) <-chan error {
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, err := box.wait(ctx, msgType, seq)
		done <- err
	}()
	return done
}

func waitPending(t *testing.T, box *responseBox, msgType uint8, seq uint32) {
	t.Helper()
	waitFor(t, time.Second, func() bool {
		box.mu.Lock()
		defer box.mu.Unlock()
		e, ok := box.entries[sessionKey{MessageType: msgType, Sequence: seq}]
		return ok && e.ch != nil
	})
}

func TestResponseBox_SecondAwaitIsRejectedAndFirstStillResolves(t *testing.T) {
	box := newResponseBox()
	first := waitAsync(box, message.MsgTypeEchoResponse, 7, time.Second)
	waitPending(t, box, message.MsgTypeEchoResponse, 7)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := box.wait(ctx, message.MsgTypeEchoResponse, 7); !errors.Is(err, errDuplicateAwait) {
		t.Fatalf("second wait: got %v, want errDuplicateAwait", err)
	}

	box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(7))
	if err := <-first; err != nil {
		t.Fatalf("first waiter: %v", err)
	}
}

func TestResponseBox_DuplicateResponseWhileBufferedKeepsFirst(t *testing.T) {
	box := newResponseBox()
	firstMsg := message.NewEchoResponse(3)
	box.deliver(message.MsgTypeEchoResponse, nil, firstMsg)
	box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(3))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := box.wait(ctx, message.MsgTypeEchoResponse, 3)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if got != firstMsg {
		t.Fatalf("got %p, want the first delivered message %p", got, firstMsg)
	}
}

func TestResponseBox_DuplicateResponseAfterWaiterSignalledDoesNotPanic(t *testing.T) {
	box := newResponseBox()
	done := waitAsync(box, message.MsgTypeEchoResponse, 4, time.Second)
	waitPending(t, box, message.MsgTypeEchoResponse, 4)

	box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(4))
	box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(4))
	if err := <-done; err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestResponseBox_CloseFailsPendingWaitImmediately(t *testing.T) {
	box := newResponseBox()
	done := waitAsync(box, message.MsgTypeEchoResponse, 5, 5*time.Second)
	waitPending(t, box, message.MsgTypeEchoResponse, 5)

	box.close()
	select {
	case err := <-done:
		if !errors.Is(err, errConnClosed) {
			t.Fatalf("got %v, want errConnClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pending wait was not released by close")
	}
}

func TestResponseBox_ClosedBoxIgnoresLateResponses(t *testing.T) {
	old := newResponseBox()
	old.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(1))
	old.close()
	old.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(1))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := old.wait(ctx, message.MsgTypeEchoResponse, 1); !errors.Is(err, errConnClosed) {
		t.Fatalf("wait on closed box: got %v, want errConnClosed", err)
	}
}

func TestResponseCause_DistinguishesNoCauseFromMissingCause(t *testing.T) {
	for name, tc := range map[string]struct {
		msg      message.Message
		wantCode uint8
		wantTag  string
	}{
		"echo has no cause":            {message.NewEchoResponse(1), 0, causeNone},
		"create session without cause": {message.NewCreateSessionResponse(0, 1), 0, causeUnknown},
		"create session with cause":    {message.NewCreateSessionResponse(0, 1, ie.NewCause(64, 0, 0, 0, nil)), 64, "64"},
		"downlink data notification ack": {
			message.NewDownlinkDataNotificationAcknowledge(0, 1, ie.NewCause(16, 0, 0, 0, nil)), 16, "16",
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, tag := responseCause(tc.msg)
			if code != tc.wantCode || tag != tc.wantTag {
				t.Fatalf("got (%d, %q), want (%d, %q)", code, tag, tc.wantCode, tc.wantTag)
			}
		})
	}
}

func TestMessageTypeTag_RequestAndResponseShareTag(t *testing.T) {
	for req, resp := range map[uint8]uint8{
		message.MsgTypeEchoRequest:              message.MsgTypeEchoResponse,
		message.MsgTypeCreateSessionRequest:     message.MsgTypeCreateSessionResponse,
		message.MsgTypeDeleteSessionRequest:     message.MsgTypeDeleteSessionResponse,
		message.MsgTypeModifyBearerRequest:      message.MsgTypeModifyBearerResponse,
		message.MsgTypeCreateBearerRequest:      message.MsgTypeCreateBearerResponse,
		message.MsgTypeModifyBearerCommand:      message.MsgTypeModifyBearerFailureIndication,
		message.MsgTypeDeleteBearerCommand:      message.MsgTypeDeleteBearerFailureIndication,
		message.MsgTypeDownlinkDataNotification: message.MsgTypeDownlinkDataNotificationFailureIndication,
	} {
		if messageTypeTag(req) != messageTypeTag(resp) {
			t.Errorf("tag(%d)=%q, tag(%d)=%q", req, messageTypeTag(req), resp, messageTypeTag(resp))
		}
	}
}

func udpAddr(port int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
}

func waitFails(t *testing.T, box *responseBox, msgType uint8, seq uint32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if msg, err := box.wait(ctx, msgType, seq); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait: got (%v, %v), want a timeout", msg, err)
	}
}

func TestResponseBox_ReplyFromAnotherPeerDoesNotSatisfyWait(t *testing.T) {
	box := newResponseBox()
	box.markSent(1, udpAddr(2123), time.Now())
	done := waitAsync(box, message.MsgTypeEchoResponse, 1, time.Second)
	waitPending(t, box, message.MsgTypeEchoResponse, 1)

	box.deliver(message.MsgTypeEchoResponse, udpAddr(9999), message.NewEchoResponse(1))
	box.deliver(message.MsgTypeEchoResponse, udpAddr(2123), message.NewEchoResponse(1))
	if err := <-done; err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestResponseBox_BufferedReplyFromAnotherPeerIsDiscarded(t *testing.T) {
	box := newResponseBox()
	sentAt := time.Now()
	// The reply beats markSent, so it can only be checked when awaited.
	box.deliver(message.MsgTypeEchoResponse, udpAddr(9999), message.NewEchoResponse(1))
	box.markSent(1, udpAddr(2123), sentAt)

	waitFails(t, box, message.MsgTypeEchoResponse, 1)
}

func TestResponseBox_ReplyArrivingBeforeMarkSentIsKept(t *testing.T) {
	box := newResponseBox()
	sentAt := time.Now()
	box.deliver(message.MsgTypeEchoResponse, udpAddr(2123), message.NewEchoResponse(1))
	box.markSent(1, udpAddr(2123), sentAt)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, err := box.await(ctx, message.MsgTypeEchoResponse, 1)
	if err != nil {
		t.Fatalf("await: %v", err)
	}
	if !r.sent.at.Equal(sentAt) || r.arrivedAt.Before(sentAt) {
		t.Fatalf("got sent=%v arrived=%v, want arrival after dispatch at %v", r.sent.at, r.arrivedAt, sentAt)
	}
}

func TestResponseBox_StaleReplyDoesNotAnswerReusedSequence(t *testing.T) {
	box := newResponseBox()
	box.deliver(message.MsgTypeEchoResponse, udpAddr(2123), message.NewEchoResponse(1))
	box.markSent(1, udpAddr(2123), time.Now().Add(time.Millisecond))

	waitFails(t, box, message.MsgTypeEchoResponse, 1)
}

func TestResponseBox_UnclaimedRepliesAndDispatchRecordsAreBounded(t *testing.T) {
	box := newResponseBox()
	for seq := range uint32(maxRetained + 10) {
		box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(seq))
		box.markSent(seq+maxRetained*2, nil, time.Now())
	}
	box.mu.Lock()
	defer box.mu.Unlock()
	if box.buffered > maxRetained || len(box.entries) > maxRetained {
		t.Errorf("buffered replies: %d (entries %d), want <= %d", box.buffered, len(box.entries), maxRetained)
	}
	if len(box.sent) > maxRetained {
		t.Errorf("dispatch records: %d, want <= %d", len(box.sent), maxRetained)
	}
}

func TestResponseBox_ExpiredRepliesAndDispatchRecordsArePruned(t *testing.T) {
	box := newResponseBox()
	box.setRetention(time.Minute)
	old := time.Now().Add(-2 * time.Minute)
	box.markSent(1, nil, old)
	box.markSent(2, nil, old)
	done := waitAsync(box, message.MsgTypeEchoResponse, 2, time.Second)
	waitPending(t, box, message.MsgTypeEchoResponse, 2)
	box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(3))

	box.mu.Lock()
	box.entries[sessionKey{MessageType: message.MsgTypeEchoResponse, Sequence: 3}].arrivedAt = old
	box.lastPrune = time.Time{}
	box.mu.Unlock()
	box.markSent(4, nil, time.Now())

	box.mu.Lock()
	_, kept1 := box.sent[1]
	_, kept2 := box.sent[2]
	_, kept3 := box.entries[sessionKey{MessageType: message.MsgTypeEchoResponse, Sequence: 3}]
	box.mu.Unlock()
	if kept1 || kept3 || !kept2 {
		t.Errorf("after prune: sent[1]=%v reply[3]=%v sent[2]=%v, want false false true", kept1, kept3, kept2)
	}
	box.deliver(message.MsgTypeEchoResponse, nil, message.NewEchoResponse(2))
	if err := <-done; err != nil {
		t.Fatalf("wait: %v", err)
	}
}
