package inbox

import "time"

// Clock lets tests control time.
type Clock interface{ Now() time.Time }

// SystemClock reads the wall clock in UTC.
type SystemClock struct{}

// Now returns the current UTC time.
func (SystemClock) Now() time.Time { return time.Now().UTC() }
