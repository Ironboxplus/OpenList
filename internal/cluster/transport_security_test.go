package cluster

import (
	"testing"
	"time"
)

// Forged frames failing AEAD authentication must NOT insert nonces into replayCache.
func TestOpenEnvelopeInvalidKeyDoesNotPolluteReplayCache(t *testing.T) {
	id, err := newIdentity()
	if err != nil {
		t.Fatal(err)
	}
	keyA, _ := deriveAEADKey([]byte("cluster-key-A"))
	keyB, _ := deriveAEADKey([]byte("cluster-key-B"))
	rc := newReplayCache(replayWindowSec)
	ts := now()

	for i := 0; i < 20; i++ {
		raw, err := sealEnvelope(keyA, id, &syncMessage{Type: "hello"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := openEnvelope(keyB, raw, ts, rc, replayWindowSec); err == nil {
			t.Fatal("openEnvelope succeeded with wrong key")
		}
	}
	rc.mu.Lock()
	n := len(rc.seen)
	rc.mu.Unlock()
	if n != 0 {
		t.Fatalf("replayCache polluted with %d unauthenticated nonces, want 0", n)
	}
}

// An unauthenticated inbound WebSocket client must not receive a hello frame or
// be registered in m.conns before sending a valid AEAD-authenticated frame.
func TestServeWSUnauthClientReceivesNoHelloAndIsNotRegistered(t *testing.T) {
	node := newTestNode(t, "server", "secret-psk")
	ws, _, err := wsDialer.Dial(wsURL(node.srv.URL), nil)
	if err != nil {
		t.Fatalf("dial ServeWS: %v", err)
	}
	defer ws.Close()

	_ = ws.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	mt, data, err := ws.ReadMessage()
	if err == nil {
		t.Fatalf("unauthenticated client received frame (type=%d len=%d) before auth", mt, len(data))
	}
	if n := len(node.m.conns.all()); n != 0 {
		t.Fatalf("unauthenticated client registered in m.conns (count=%d), want 0", n)
	}
}
