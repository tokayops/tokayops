package outbound

import (
	"bytes"
	"os"
	"testing"
	"time"
)

// The editor warns with the same window the slot uses. The two live in
// different languages, and a quiet edit of either one would let a policy
// save a pair the slot then drops, or warn about a pair the slot allows.
func TestTheEditorUsesTheCallSlotWindow(t *testing.T) {
	if PhoneSlotWindow != 5*time.Minute {
		t.Fatalf("PhoneSlotWindow = %s, want 5m", PhoneSlotWindow)
	}
	body, err := os.ReadFile("../../web/js/core/policy-warnings.js")
	if err != nil {
		t.Fatalf("read the editor window: %v", err)
	}
	const line = "export const CALL_SLOT_WINDOW_SECONDS = 5 * 60;"
	if !bytes.Contains(body, []byte(line)) {
		t.Fatalf("the editor window is not %s", PhoneSlotWindow)
	}
}
