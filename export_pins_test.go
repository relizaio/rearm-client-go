package rearm

import "time"

// WallClockNow reads the wall clock of the session refresh (tests only).
func WallClockNow() time.Time { return wallClock() }
