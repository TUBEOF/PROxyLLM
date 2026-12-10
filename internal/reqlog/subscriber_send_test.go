package reqlog

// send's return value is the hub's contract: true means the event reached the
// subscriber, false means it is gone. A flipped value would keep broadcasting
// to a dropped subscriber or report a delivered row that was never buffered.

import "testing"

func TestSubscriberSend_ClosedReturnsFalse(t *testing.T) {
	sub := &subscriber{ch: make(chan Event, subBuffer), closed: true}
	if sub.send(Event{Kind: EventLog}) {
		t.Fatal("send on a closed subscriber must report false")
	}
}

func TestSubscriberSend_BufferedReturnsTrue(t *testing.T) {
	sub := &subscriber{ch: make(chan Event, subBuffer)}
	if !sub.send(Event{Kind: EventLog}) {
		t.Fatal("send with buffer space must report true")
	}
	if len(sub.ch) != 1 {
		t.Fatalf("buffer length = %d, want 1", len(sub.ch))
	}
}

func TestSubscriberSend_FullRunningBufferEvictsAndReturnsTrue(t *testing.T) {
	sub := &subscriber{ch: make(chan Event, subBuffer)}
	for i := 0; i < subBuffer; i++ {
		sub.ch <- Event{Kind: EventLog, Row: &LogRow{ID: int64(i + 1)}}
	}
	if !sub.send(Event{Kind: EventRunning}) {
		t.Fatal("a running snapshot must report true after evicting the oldest slot")
	}
	if len(sub.ch) != subBuffer {
		t.Fatalf("buffer length = %d, want %d", len(sub.ch), subBuffer)
	}
	if ev := <-sub.ch; ev.Row == nil || ev.Row.ID != 2 {
		t.Fatalf("oldest surviving event = %+v, want row 2 (row 1 evicted)", ev)
	}
}

func TestSubscriberSend_FullLogBufferDropsAndCloses(t *testing.T) {
	sub := &subscriber{ch: make(chan Event, subBuffer)}
	for i := 0; i < subBuffer; i++ {
		sub.ch <- Event{Kind: EventLog}
	}
	if sub.send(Event{Kind: EventLog}) {
		t.Fatal("a log event into a full buffer must report false")
	}
	if !sub.closed {
		t.Fatal("the dropped subscriber must be marked closed")
	}
}
