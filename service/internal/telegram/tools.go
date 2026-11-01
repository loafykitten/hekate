package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/loafykitten/hekate/service/internal/agent"
)

// Bounds on what she sends.
const (
	maxMessage   = 12000 // characters in one telegram_send; about four messages
	maxSendsDay  = 30    // telegram_send calls in any 24 hours, against a runaway loop
	sendWindow   = 24 * time.Hour
	toolTimeout  = 2 * time.Minute
	notSetUpText = "Telegram isn't set up on Hekate, so nothing was sent. Offer it on screen instead; " +
		"Telegram needs HEKATE_TELEGRAM_BOT_TOKEN and HEKATE_TELEGRAM_CHAT_ID in hekate.env."
)

var errNotConfigured = errors.New("telegram is not configured")

// Message sends Markdown to the owner's chat, formatted, in as many messages as
// it takes. It reports how many went out, which on an error is the ones before it.
func (s *Service) Message(ctx context.Context, md string) (int, error) {
	if !s.Configured() {
		return 0, errNotConfigured
	}
	parts := split(md, maxText)
	for i, part := range parts {
		if err := s.sendPart(ctx, part); err != nil {
			return i, err
		}
	}
	return len(parts), nil
}

// sendPart sends one message as HTML, and as plain text if Telegram refuses the HTML.
func (s *Service) sendPart(ctx context.Context, md string) error {
	params := map[string]any{
		"chat_id": s.chat, "text": toHTML(md), "parse_mode": "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	err := s.callFor(ctx, "sendMessage", params)
	var refused *apiError
	if errors.As(err, &refused) && ctx.Err() == nil {
		s.log.Warn("telegram refused the formatting; sending it plain", "error", err)
		params["text"] = md
		delete(params, "parse_mode")
		err = s.callFor(ctx, "sendMessage", params)
	}
	return err
}

// callFor makes one call, bounded like any send.
func (s *Service) callFor(ctx context.Context, method string, params any) error {
	ctx, cancel := context.WithTimeout(ctx, s.sendFor)
	defer cancel()
	return s.call(ctx, method, params, nil)
}

// allow counts a telegram_send against the daily bound.
func (s *Service) allow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := s.sends[:0]
	for _, t := range s.sends {
		if now.Sub(t) < sendWindow {
			kept = append(kept, t)
		}
	}
	s.sends = kept
	if len(s.sends) >= maxSendsDay {
		return false
	}
	s.sends = append(s.sends, now)
	return true
}

// Tools returns telegram_send. It's there even when Telegram isn't set up, so
// she can say so instead of guessing.
func (s *Service) Tools() []agent.Tool {
	return []agent.Tool{{
		Name: "telegram_send",
		Description: "Send the owner a message on Telegram, to keep on their phone. Use it when they ask you to send, " +
			"text or message them something (\"send me the steps\", \"text me that link\"), after you've gathered what " +
			"it needs. Write the finished message itself so it stands on its own: a short first line saying what it is, " +
			"numbered steps, full links. Markdown works: **bold**, *italics*, `code`, [text](https://…), - lists, " +
			"# headings and ``` blocks. A long one arrives as several messages.",
		Schema: json.RawMessage(fmt.Sprintf(`{"type":"object","required":["text"],"properties":{
			"text":{"type":"string","maxLength":%d,"description":"The message, in Markdown."}}}`, maxMessage)),
		Effect:  agent.EffectExternal,
		Label:   "Sending it to Telegram",
		Timeout: toolTimeout,
		Run: func(ctx context.Context, raw json.RawMessage) (agent.Result, error) {
			var a struct {
				Text string `json:"text"`
			}
			if err := agent.DecodeArgs(raw, &a); err != nil {
				return agent.Result{}, err
			}
			text := strings.TrimSpace(a.Text)
			switch n := runeLen(text); {
			case n == 0:
				return agent.Result{}, errors.New("the message is empty")
			case n > maxMessage:
				return agent.Result{}, fmt.Errorf("the message is %d characters; at most %d go in one send, so shorten it or split it over two", n, maxMessage)
			}
			if !s.Configured() {
				return agent.Result{Content: notSetUpText}, nil
			}
			if !s.allow() {
				return agent.Result{}, fmt.Errorf("%d messages already went to Telegram in the last day, the most allowed; nothing was sent", maxSendsDay)
			}
			sent, err := s.Message(ctx, text)
			switch {
			case err != nil && sent > 0:
				return agent.Result{}, fmt.Errorf("only the first %d part(s) reached Telegram, then: %w", sent, err)
			case err != nil:
				return agent.Result{}, fmt.Errorf("nothing was sent: %w", err)
			case sent > 1:
				return agent.Result{Content: fmt.Sprintf("Sent on Telegram, as %d messages.", sent)}, nil
			default:
				return agent.Result{Content: "Sent on Telegram."}, nil
			}
		},
	}}
}
