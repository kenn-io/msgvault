### New features

- `msgvault version --json` prints the build record: version, full commit,
  build time, commit time, and who distributes the binary. Fields the build did
  not stamp are left out.

### Bug fixes

- A build from a GitHub release tarball, such as a Homebrew source build, now
  reports its full commit and the time of that commit instead of
  `commit: unknown`.
