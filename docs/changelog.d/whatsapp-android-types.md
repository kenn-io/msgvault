### Bug fixes

- Android WhatsApp imports now keep documents and their captions instead of skipping them, and label audio, video, GIFs, and stickers correctly. Contact cards and locations no longer show as having an attachment. Import your `msgstore.db` again to correct an existing archive. To also add the document files and mark older stickers as stickers, set `--media-dir` to the folder that the file paths in `msgstore.db` start from. For paths that begin with `Media/`, that is the folder that contains `Media`.
