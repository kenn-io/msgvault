### Improvements

- Searching with a Gmail operator that msgvault does not support, such as
  `is:unread` or `in:inbox`, now returns an error that suggests a replacement
  where one exists and shows how to search for the literal text. Previously it
  searched for the operator as text and usually found nothing.
  `rfc822msgid:` and `header:` have no equivalent.
