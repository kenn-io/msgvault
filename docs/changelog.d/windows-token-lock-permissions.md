### Bug fixes

- On Windows, saving a provider credential, server API key, or default CardDAV
  login now keeps an inheritable owner-only ACL on the token directory instead
  of stripping inherited access from existing Google OAuth `.json.lock` files.
  Re-saving a credential also restores access to lock files stripped by earlier
  releases.
