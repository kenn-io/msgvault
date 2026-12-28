### Bug fixes

- Newly imported email keeps its sent time when the date omits seconds, uses a two-digit year like `26` or the time zone `UT`, or ends with multiple comments. Previously, date searches could place the message on its delivery day or miss it entirely. Existing archives are unchanged.
