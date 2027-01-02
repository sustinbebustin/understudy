package launcher

import "time"

// SetCreateTimeout replaces CreateTimeout for l, so a test need not wait
// that long. Call it before Start.
func SetCreateTimeout(l *Launcher, d time.Duration) { l.createTimeout = d }
