package operations

import "testing"

// TestSessionHandoffNotifiesTheProgramHub guards the callback of the host
// passes: a pass inside End or Cancel changes the Program console as well as
// the Displays, so the callback notifies both hubs once.
func TestSessionHandoffNotifiesTheProgramHub(t *testing.T) {
	var displays, program int
	notify := publicationNotifier(OpenConfig{
		NotifyDisplays: func() { displays++ },
		NotifyProgram:  func() { program++ },
	})
	notify()
	if displays != 1 || program != 1 {
		t.Fatalf("notifications = Displays %d, Program %d, want 1 and 1", displays, program)
	}
	publicationNotifier(OpenConfig{})()
}
