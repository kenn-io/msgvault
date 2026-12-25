package fileutil

// FullDiskAccessHint explains a macOS permission error on a protected folder.
// Imports run in the daemon, which may not share the calling terminal's access.
const FullDiskAccessHint = "on macOS, the msgvault background service reads these files, " +
	"and it has your terminal's Full Disk Access only if that terminal started it; " +
	"from a terminal that has Full Disk Access, run `msgvault daemon restart` " +
	"(with the same --home, --config, or MSGVAULT_HOME as the import, if used), then import again; " +
	"if launchd or another supervisor runs the service, give that service Full Disk Access " +
	"and restart it there instead"
