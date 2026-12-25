package fileutil

// FullDiskAccessHint explains a macOS permission error on a protected folder.
// Imports run in the daemon, so the calling terminal's access does not apply.
const FullDiskAccessHint = "on macOS, the msgvault background service reads these files, " +
	"so your terminal's Full Disk Access doesn't apply to it; from a terminal that has Full Disk Access, " +
	"run `msgvault daemon restart`, then import again"
