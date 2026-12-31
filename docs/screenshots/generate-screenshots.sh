#!/usr/bin/env bash
# Runs inside the Docker container. Drives tmux + freeze to produce SVG screenshots.
set -euo pipefail

OUTPUT_DIR="${1:-/output}"
FREEZE_CFG="/tapes/freeze.json"
SESSION="mv"
SVG_FONT_FAMILY="Liberation Mono, Menlo, Monaco, Consolas, Courier New, monospace"
DARK_BACKGROUND_RESPONSE=$'\033]11;rgb:1a1a/1b1b/2626\033\\'

mkdir -p "$OUTPUT_DIR"

# Helper: wait until two consecutive ANSI captures match and show no loading
# spinner, so no pending query or partial redraw lands in an SVG. Some loads
# draw a spinner that never advances, so matching captures alone can be stale.
wait_stable() {
    local timeout="${1:-15}"
    local elapsed=0
    local prev=""
    local cur=""
    while true; do
        cur="$(tmux capture-pane -pet "$SESSION")"
        if [[ -n "$prev" && "$cur" == "$prev" && ! "$cur" =~ [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] ]]; then
            return 0
        fi
        prev="$cur"
        sleep 0.25
        elapsed=$((elapsed + 1))
        if [[ $elapsed -ge $((timeout * 4)) ]]; then
            echo "  WARNING: tmux pane did not stabilize within ${timeout}s" >&2
            return 1
        fi
    done
}

# Helper: capture current tmux pane to SVG via freeze, optionally editing the
# text with a sed expression first
capture() {
    local name="$1"
    local edit="${2:-}"
    local output_path="$OUTPUT_DIR/${name}.svg"
    wait_stable
    tmux capture-pane -pet "$SESSION" | sed -E "$edit" | freeze -o "$output_path" --language ansi -c "$FREEZE_CFG"
    sed -i "s/font-family=\"Liberation Mono\"/font-family=\"$SVG_FONT_FAMILY\"/g" "$output_path"
    echo "  captured $name.svg"
}

# Helper: send keys and wait
send() {
    tmux send-keys -t "$SESSION" "$@"
}

# Helper: poll tmux pane until a pattern appears (or timeout). Matches plain
# text by default; pass -pet as the third argument to match ANSI output.
wait_until() {
    local pattern="$1"
    local timeout="${2:-30}"
    local flags="${3:--pt}"
    local elapsed=0
    while ! tmux capture-pane "$flags" "$SESSION" | grep -Eq "$pattern"; do
        sleep 0.5
        elapsed=$((elapsed + 1))
        if [[ $elapsed -ge $((timeout * 2)) ]]; then
            echo "  WARNING: timed out waiting for pattern: $pattern"
            tmux capture-pane -pt "$SESSION" >&2
            return 1
        fi
    done
}

# --- Bring the demo schema and search index current, then build the analytics cache ---
echo "==> Building analytics cache..."
(
    trap "msgvault --local daemon stop >/dev/null" EXIT
    msgvault --local database init >/dev/null
    msgvault --local fts rebuild >/dev/null
    msgvault --local cache build --full-rebuild
)

# --- Start tmux session ---
# Set terminal options before creating the session so the pane inherits them
tmux -f /dev/null set-option -g default-terminal "tmux-256color" \; \
    set-option -ga terminal-overrides ",*:Tc" \; \
    new-session -d -s "$SESSION" -x 120 -y 40
# The default prompt depends on the container user and can show the container ID.
tmux send-keys -t "$SESSION" "export COLORTERM=truecolor TZ=UTC LC_ALL=C.UTF-8 PS1='$ '" Enter
sleep 0.3

# =====================
# TUI Screenshots
# =====================
echo "==> TUI screenshots"

send "MSGVAULT_HOME=/data msgvault tui" Enter
wait_until "Sender"
# The detached tmux session has no terminal emulator to answer Bubble Tea's
# OSC 11 background-color query. Supply the dark canvas color used by freeze so
# adaptive TUI styles select their dark palette before any capture.
send -l "$DARK_BACKGROUND_RESPONSE"
wait_until "alex.chen@gmail.com"
# Confirm the dark title bar background (#333333 -> 48;2;51;51;51 or 256-color 48;5;236)
# has rendered before taking any screenshot.
wait_until '48;(2;51;51;51|5;236)[;m]' 30 -pet

# 1. Senders view (default)
sleep 0.5
capture "tui-senders"

# All messages view: press a to show individual messages
send "a"
wait_until "Date"
sleep 0.5
capture "tui-all-messages"

# Message detail: press Enter to view a message
send Enter
wait_until "Subject:"
sleep 0.5
capture "tui-message-detail"

# Back to senders
send Escape
sleep 0.5
send Escape
sleep 0.5
wait_until "Sender"
sleep 0.5

# 2. Drill into a sender
send Down
sleep 0.3
send Down
sleep 0.3
send Down
sleep 0.3
send Enter
wait_until "Date"
sleep 0.5
capture "tui-drilldown"

# Go back to senders for thread screenshot
send Escape
sleep 0.5

# Thread view: search for sarah.benson to find the curated thread
send "/"
sleep 0.5
send -l "sarah.benson"
sleep 1.5
send Enter
sleep 0.5
wait_until "sarah.benson@company.io"

# Drill into Sarah Benson
send Enter
wait_until "Date"
sleep 0.5

# Find the Infrastructure Migration thread and open it
send "T"
wait_until "Thread \(10 messages\)"
capture "tui-thread"

# Go back to top-level senders
send Escape
sleep 0.5
send Escape
sleep 0.5
send Escape
sleep 0.5
wait_until "Sender"
sleep 0.5

# Sub-grouping: drill into a sender first, then press g to re-aggregate
send Down
sleep 0.3
send Down
sleep 0.3
send Down
sleep 0.3
send Enter
wait_until "Date"
sleep 0.5
send "g"
wait_until "Recipient"
sleep 0.5
capture "tui-subgroup-recipients"

# Switch to time grouping (t jumps directly to Time from any view)
send "t"
wait_until "Time"
sleep 0.5
capture "tui-subgroup-time"

# Navigate back to top-level
send Escape
sleep 0.5
send Escape
sleep 1

# --- Search screenshots (at top-level Senders) ---
wait_until "Sender"

# Search for a sender
send "/"
sleep 0.5
send -l "benson"
sleep 1.5
# Enter to confirm/fix the search
send Enter
sleep 0.5
wait_until "benson@"
capture "tui-search-sender"

# Drill into the benson result
send Enter
wait_until "Date"
sleep 0.5
capture "tui-search-drilldown"

# Search within the drilled-down messages
send "/"
sleep 0.5
send -l "migration"
wait_until "> migration"
wait_until "Search Results"
wait_until "4 msgs"
capture "tui-search-subject"

# Clear search and return to top-level Senders
send Escape
sleep 0.5
send Escape
sleep 0.5
send Escape
sleep 0.5
wait_until "Sender"
sleep 0.5

# Filter modal screenshot
send "f"
wait_until "Filter Messages"
sleep 0.5
capture "tui-filter-modal"
send Enter
sleep 0.5

# 3. Domains view (cycle: Sender -> Sender Name -> Recipient -> Recipient Name -> Domain)
send "g"
wait_until "Sender"
sleep 0.3
send "g"
wait_until "Recipient"
sleep 0.3
send "g"
wait_until "Recipient Name"
sleep 0.3
send "g"
wait_until "Domain"
sleep 0.5
capture "tui-domains"

# 4. Labels view
send "g"
wait_until "Label"
sleep 0.5
capture "tui-labels"

# 5. Time view - capture all three granularities (t jumps past Lists to Time)
send "t"
wait_until "Time"
sleep 0.5
# Default is monthly
capture "tui-time"
capture "tui-time-monthly"

# Cycle to daily
send "t"
wait_until "Time \(Day\)"
capture "tui-time-daily"

# Cycle to yearly
send "t"
wait_until "Time \(Year\)"
capture "tui-time-yearly"

# 6. Multi-row selection (back to Sender first)
# From Time, cycle: Sender
send "g"
wait_until "Sender"
sleep 0.5
# Deletion stages one account at a time, so scope to the first account.
send "A"
wait_until "Select Account"
send Down
sleep 0.3
send Enter
wait_until "Email\] - [a-z]"
sleep 0.5
send Down
sleep 0.3
send Space
sleep 0.3
send Down
sleep 0.3
send Space
sleep 0.3
send Down
sleep 0.3
send Space
sleep 0.5
capture "tui-selection"

# 7. Group deletion confirmation dialog (d stages the selected senders)
send Down
sleep 0.3
send d
wait_until "Confirm Deletion"
sleep 0.5
capture "tui-deletion"

# Cancel and quit
send "n"
sleep 0.5
send "q"
wait_until "Are you sure you want to quit"
send "y"
wait_until '^\$[[:space:]]*$'

# =====================
# CLI Screenshots
# =====================
echo "==> CLI screenshots"

send "clear" Enter
sleep 0.5

# 8. stats
send "msgvault stats" Enter
wait_until "Size:"
wait_until '^\$[[:space:]]*$'
# The daemon's background work keeps changing the demo database's size, so show
# a fixed one.
capture "stats" 's/^(  Size: +)[0-9.]+ [KMG]B/\132.00 MB/'

# 9. list-senders
send "clear" Enter
sleep 0.5
send "msgvault list-senders --limit 15" Enter
wait_until "Showing 15 results"
wait_until '^\$[[:space:]]*$'
capture "list-senders"

# Cleanup
tmux kill-session -t "$SESSION" 2>/dev/null || true

echo ""
echo "Done! Generated $(ls "$OUTPUT_DIR"/*.svg 2>/dev/null | wc -l) SVG files in $OUTPUT_DIR"
