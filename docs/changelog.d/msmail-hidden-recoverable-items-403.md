### Bug fixes

- Microsoft Graph mail sync now marks a removed message deleted when Exchange returns a `403 ErrorAccessDenied` store-ID error for an item in a hidden Recoverable Items folder, instead of stalling sync at that folder until permanent purge.
