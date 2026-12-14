### Bug fixes

`backup restore --overwrite` now refuses a destination home owned by another running daemon and holds that destination's exclusion locks through publication.
