### Bug fixes

- `calendar update --scope all` with a later meeting of a series now changes the time of every meeting and keeps the first date. Before, the series started at the meeting you picked and lost all earlier ones. A new date that is neither the picked meeting's nor the first one's is refused.
