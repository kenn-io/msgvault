### Bug fixes

- Slack, Matrix, and Telegram syncs now preserve channel, room, and group
  include/exclude rules across Slack channel renames, Matrix room upgrades, and
  Telegram basic-group-to-supergroup migrations, and stop before archiving when
  a configured channel name, room ID, or chat key matches nothing. With several
  accounts of one type, which share these lists, they log a warning instead.
