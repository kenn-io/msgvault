### Bug fixes

- `backup restore` now says when it restores a `config.toml`, and names the settings in it that run a program or lead to another archive.
- `backup restore` makes the restored `config.toml`, client secret, and token files readable only by you. Before, files from a Windows snapshot were open to other users on macOS and Linux, and on Windows only the token files were protected.
