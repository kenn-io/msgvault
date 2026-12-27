package fileutil

// FullDiskAccessHint tells the user how to clear a macOS permission error on a
// protected folder. Imports run in the daemon, which has the calling terminal's
// access only if that terminal started it.
const FullDiskAccessHint = "on macOS, run `msgvault daemon restart` " +
	"(with the same --home, --config, or MSGVAULT_HOME as the import, if used) " +
	"from a terminal that has Full Disk Access, then import again; " +
	"if launchd or another supervisor runs the daemon, give the daemon Full Disk Access " +
	"and restart it there instead"
