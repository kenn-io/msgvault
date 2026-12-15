package caldav

// These tests load named time zones. Builds use -trimpath, so Go cannot fall
// back to the zone database in GOROOT.
import _ "time/tzdata"
