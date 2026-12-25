### Bug fixes

- Without an API key, the daemon no longer answers reads that web pages of other
  sites make through your browser. With `cors_origins = ["*"]`, any page could
  read the archive. To allow a site, list its exact origin in `cors_origins`.
