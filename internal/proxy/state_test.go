package proxy

import "testing"

// TestSessionTxStateComposition verifies the dual-signal transaction state
// machine: SQL text intent and the backend ReadyForQuery status byte are
// OR-combined so both faithful backends and minimal mocks converge correctly.
func TestSessionTxStateComposition(t *testing.T) {
	// Minimal mock that always reports ReadyForQuery 'I': SQL text drives it.
	s := &Session{}
	s.applyReadyStatus('I')
	if s.pinned() {
		t.Fatal("fresh session must not be pinned")
	}
	s.applyTxText("BEGIN")
	if !s.inTransaction || !s.pinned() {
		t.Fatal("BEGIN text must pin the session to primary")
	}
	s.applyTxText("SELECT 1") // non-control text must not clear the flag
	if !s.inTransaction {
		t.Fatal("ordinary statement inside tx must keep the pin")
	}
	s.applyTxText("COMMIT")
	if s.inTransaction || s.pinned() {
		t.Fatal("COMMIT text must release the transaction pin")
	}

	// Faithful backend status drives the extended-protocol path (no SQL text
	// transition for some messages), including the failed-transaction 'E'.
	s2 := &Session{}
	s2.applyReadyStatus('T')
	if !s2.inTransaction || !s2.pinned() {
		t.Fatal("ReadyForQuery 'T' must pin the session")
	}
	s2.applyReadyStatus('E')
	if !s2.inTransaction {
		t.Fatal("ReadyForQuery 'E' (failed tx block) must keep the pin")
	}
	s2.applyReadyStatus('I')
	if s2.inTransaction {
		t.Fatal("ReadyForQuery 'I' after rollback must clear backend tx state")
	}

	// OR composition: a stale text flag must not override a backend idle
	// status once the ending statement has been processed; and a backend
	// 'E' must keep the pin even if text processing already saw COMMIT fail.
	s3 := &Session{}
	s3.txText = true
	s3.applyReadyStatus('I')
	if !s3.inTransaction {
		t.Fatal("txText alone must keep effective state true before end-text")
	}
	s3.applyTxText("ROLLBACK")
	if s3.inTransaction {
		t.Fatal("ROLLBACK text + backend 'I' must clear effective state")
	}

	s4 := &Session{}
	s4.applyTxText("COMMIT") // text says end...
	s4.applyReadyStatus('E') // ...but backend reports the commit failed, tx open
	if !s4.inTransaction {
		t.Fatal("backend 'E' must keep routing on primary after failed COMMIT")
	}

	// Session variable pin is independent of transaction state and sticky.
	s5 := &Session{}
	s5.hasSessionVariables = true
	s5.applyTxText("COMMIT")
	if !s5.pinned() {
		t.Fatal("session-variable pin must survive COMMIT")
	}
}
