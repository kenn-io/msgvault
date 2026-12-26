### Bug fixes

- **Run the NAS container as your own account.** The Docker Compose file that `msgvault setup` generates ran msgvault as root, which stopped with `/data is not owned by current user` when your own account owned the copied folder. It now uses the user and group IDs in a `.env` file you create on the server, and the setup output prints the command. See [Move an older bundle off root](/docs/guides/remote-deployment/#move-an-older-bundle-off-root) to switch a bundle you already deployed.
