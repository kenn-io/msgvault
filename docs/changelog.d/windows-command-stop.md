### Bug fixes

- On Windows, a sync, import, or deletion run that the daemon cancels now stops by itself and saves its progress. The daemon used to end the command's process, so the progress since its last checkpoint was lost.
