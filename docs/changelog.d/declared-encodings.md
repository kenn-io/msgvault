### Bug fixes

- Mail and Outlook imports now read more character encodings from message headers and HTML, and calendar imports recognize UTF-16 files. Run `msgvault repair-derived` to correct archived email in place from retained originals. Previously imported Outlook messages keep their stored text.
