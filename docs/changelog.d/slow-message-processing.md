### Bug fixes

- Keep sync, indexing, search, and the message view responsive on messages with
  unusual text, such as very long runs of punctuation, thousands of unfinished
  HTML tags, or badly formed inline styles. One such message could take minutes
  or hours to process and hold up everything behind it.
- Skip photos with a side longer than 65,535 pixels in built-in photo indexing.
  Scaling a very long, thin image could use gigabytes of memory.
