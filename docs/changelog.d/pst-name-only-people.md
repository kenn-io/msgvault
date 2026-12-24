### Bug fixes

- PST import now lets you find senders and recipients that Outlook saved by name only when a message has no internet headers, so `from:casey` and `to:casey` both work. These people appear with a placeholder address ending in `@pst.invalid`. A recipient address that Outlook saved in quotes can now be found with `to:`.
