### Bug fixes

- Email syncs on a large archive no longer stall for hours or days before fetching new mail. The text rebuild that runs at the start of a sync now reads each archived message once, instead of rereading the rest of the archive for every message.
