package api

import (
	"testing"
)

func TestBatch2_BUG02_SSEBrokerQueueOverflowMarksResyncRequired(t *testing.T) {
	b := NewSSEBroker()
	defer b.Close()

	sub, ok := b.subscribe("sess_slow")
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer b.unsubscribe(sub)

	// Fill subscriber buffer (128) completely without reading.
	for i := 0; i < defaultSSESubscriberBuf; i++ {
		b.Publish("assistant_delta", "sess_slow", map[string]int{"i": i})
	}
	if sub.resyncNeeded.Load() {
		t.Fatal("resyncNeeded should be false before overflow")
	}

	// One more publish overflows the buffer and MUST flag resyncNeeded + signal resyncNotify.
	b.Publish("run_completed", "sess_slow", map[string]string{"session_id": "sess_slow"})
	if !sub.resyncNeeded.Load() {
		t.Fatal("expected resyncNeeded=true after slow-consumer buffer overflow")
	}
	select {
	case <-sub.resyncNotify:
	default:
		t.Fatal("expected resyncNotify channel to be signaled on buffer overflow")
	}
}
