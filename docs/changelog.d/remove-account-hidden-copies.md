### Bug fixes

- `msgvault remove-account` no longer leaves messages hidden in your other accounts after deduplication. If it would delete the only visible copy, it refuses and gives the `msgvault deduplicate --undo` command to run before you try again.
