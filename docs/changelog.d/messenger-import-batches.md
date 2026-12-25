### Improvements

- `import-messenger` writes messages in batches, so large Facebook Messenger exports import faster. A message that fails to save is skipped whole, with no partial copy left in the archive. The summary says to run the import again to retry it, and an interrupted import resumes from the first conversation with a failed message.
