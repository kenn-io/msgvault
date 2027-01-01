### Bug fixes

- SMS Backup & Restore imports now accept older backups whose XML root element is `<allsms>`. If a Google Drive source already skipped an `<allsms>` file before upgrading, download it and import it locally with `msgvault import-synctech-sms`.
