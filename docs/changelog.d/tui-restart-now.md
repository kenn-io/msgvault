### Improvements

- TUI Settings, People inference controls, and Codex setup (once a profile is selected) offer `R` to restart msgvault after a change that needs a restart, including a foreground `msgvault serve`. Running syncs stop, and unsaved edits must be saved or discarded first. When msgvault is back, Settings shows "msgvault restarted." and you keep your place. If the restart fails, Settings shows the manual restart steps. The open TUI decides at launch whether to offer semantic search and keeps results it already loaded, so Settings also says to relaunch it.
