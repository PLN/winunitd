package timers

import "testing"

func TestPlatformBootID(t *testing.T) {
	if id := platformBootID(); id == 0 || id != DefaultClock().BootID {
		t.Fatalf("boot counter = %d, default clock has %d", id, DefaultClock().BootID)
	}
}
