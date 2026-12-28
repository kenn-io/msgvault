### Bug fixes

- Reimporting a WhatsApp text export no longer counts an attachment as stored when its archived file is gone. The import restores the file if `--media-dir` has an identical copy, and otherwise counts it as missing.
