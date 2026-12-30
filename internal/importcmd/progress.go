package importcmd

import (
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/signalandroid"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/whatsapp"
)

// chatProgress prints one updating line for a WhatsApp or Signal import.
type chatProgress struct {
	archive     Archive
	startTime   time.Time
	lastPrint   time.Time
	currentChat string
}

func (p *chatProgress) OnStart() {
	p.startTime = time.Now()
	p.lastPrint = time.Now()
}

func (p *chatProgress) OnChatStart(_, chatTitle string, _ int) {
	p.currentChat = chatTitle
	// Don't print every chat start — too noisy for 13k+ chats.
}

func (p *chatProgress) OnProgress(processed, added, skipped int64) {
	// Throttle output to every 2 seconds.
	if time.Since(p.lastPrint) < 2*time.Second {
		return
	}
	p.lastPrint = time.Now()

	elapsed := time.Since(p.startTime)
	rate := 0.0
	if elapsed.Seconds() >= 1 {
		rate = float64(added) / elapsed.Seconds()
	}
	chat := ""
	if p.currentChat != "" {
		// Truncate long chat names and sanitize to prevent terminal injection.
		name := textutil.SanitizeTerminal(p.currentChat)
		if len(name) > 30 {
			name = textcut.PrefixBytes(name, 27) + "..."
		}
		chat = " | Chat: " + name
	}
	p.archive.printf("\r  Processed: %d | Added: %d | Skipped: %d | Rate: %.0f/s | Elapsed: %s%s    ",
		processed, added, skipped, rate, cliprogress.FormatDuration(elapsed, cliprogress.DurationSpaced), chat)
}

func (p *chatProgress) OnChatComplete(string, int64) {
	// Quiet — progress line shows the aggregate.
}

func (p *chatProgress) OnError(err error) {
	p.archive.printf("\nWarning: %s\n", textutil.SanitizeTerminal(err.Error()))
}

type whatsappProgress struct{ chatProgress }

func (p *whatsappProgress) OnComplete(*whatsapp.ImportSummary) { p.archive.printf("\n") }

type signalProgress struct{ chatProgress }

func (p *signalProgress) OnComplete(*signalandroid.ImportSummary) { p.archive.printf("\n") }
