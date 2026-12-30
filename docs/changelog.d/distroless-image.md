### Upgrade notes

- **The container image no longer includes a shell or `wget`.** It is now distroless, and still runs as UID and GID 1000. If your `docker-compose.yml` has a `healthcheck:` block that runs `wget`, as bundles from `msgvault setup` did, delete that block. The image has its own health check, `msgvault daemon status --check`. A `[sync] alert_command` that is a shell script needs a statically linked program or an image that adds a shell.
