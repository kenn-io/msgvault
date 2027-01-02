### Upgrade notes

- **Local photo search turns on automatically with search by meaning.** When `[vector] enabled = true` and `[vector.multimodal]` leaves `enabled`, `provider`, `endpoint`, `model`, `api_key_env`, and `capabilities_file` unset (with images on and video and GIFs off), msgvault runs built-in photo search locally and downloads about 650 MB of models on first use. Set `enabled = false` under `[vector.multimodal]` to keep it off, or set `provider = "voyage"` before running `msgvault multimodal probe` for a new Voyage setup.
