### Bug fixes

- CardDAV unpublishing now warns before deleting synced card details that msgvault does not keep in the person profile (such as a birthday, postal address, photo, or note). The CLI (`msgvault person unpublish`) and Web UI list the affected details and ask for confirmation; non-interactive CLI runs require `--yes`, and `DELETE /api/v1/carddav/publications/{person_id}` returns `409` (`carddav_unsaved_card_details`) unless `discard_unsaved_details=true` is passed.
