### Improvements

- The web app remembers the theme and table density you pick, in **Display** or in **Settings**, across new tabs and browser restarts. They're no longer set in `config.toml`, so if you set `theme` or `density` under `[web]`, pick them again once in each browser. The pick is remembered per web address, so set a fixed `server.api_port` to keep it across daemon restarts.
