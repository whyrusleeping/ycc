package session

import (
	"strings"
	"testing"

	"github.com/whyrusleeping/ycc/internal/event"
)

func TestLinkedSessionSummary(t *testing.T) {
	url := "https://example.org/coverage?filter=" + strings.Repeat("x", 170)
	evs := []event.Event{
		{Type: event.UserInput, Data: map[string]any{"text": "[Coverage report](" + url + ") needs fixing"}},
		{Type: event.SessionIdle, Data: map[string]any{"report": "[Your coverage link now works](" + url + "). See [the **capture** request](docs/capture_(request).md)."}},
	}
	if got := deriveTitle(evs); got != "Coverage report needs fixing" {
		t.Errorf("title = %q", got)
	}
	if got := sessionTurnEnd(evs).preview; got != "Your coverage link now works. See the capture request." {
		t.Errorf("preview = %q", got)
	}
	evs[0].Data["text"] = url + "\nWhy is this empty?"
	if got := deriveTitle(evs); got != "example.org/coverage Why is this empty?" {
		t.Errorf("URL-led title = %q", got)
	}
}

func TestLiteralLinkSyntaxInSessionSummary(t *testing.T) {
	const s = "Explain `[label](path)`"
	if got := summaryTitle(s); got != s {
		t.Errorf("title = %q", got)
	}
	if got := replyPreview(s); got != "Explain [label](path)" {
		t.Errorf("preview = %q", got)
	}
}
