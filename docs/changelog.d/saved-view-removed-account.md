### Bug fixes

- After you upgrade, adding an account no longer redirects a removed account’s saved views to the new account. If msgvault already reused the account number before the upgrade, recreate the affected views. The web app dims views whose accounts are all gone, and the API and MCP report why they can’t run. Older msgvault binaries refuse the upgraded archive.
