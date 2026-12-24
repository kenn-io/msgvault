### New features

- On SQLite, choose Nemotron 3.5 Embed 8B Q4_K_M for message search on a running local or shared Kennembed server. Setup estimates storage and keeps existing search available during the rebuild. Granite remains the default.
- If another app recorded a Nemotron server for msgvault to use and msgvault has no text embedding provider configured, msgvault now uses that server at its next start on SQLite, with no setup. Search by meaning is unavailable until the message index is rebuilt; keyword search keeps working.
