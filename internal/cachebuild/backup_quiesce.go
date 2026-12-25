package cachebuild

import (
	"time"
)

// BuilderLockPollInterval is how often backup quiesce retries the
// analytics builder lock while another builder holds it.
const BuilderLockPollInterval = 50 * time.Millisecond
