package line

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"

	"github.com/line/line-bot-sdk-go/v7/linebot"
)

const (
	webhookPath  = "/channels/line/webhook"
	maxBodyBytes = 1 << 20 // 1 MB, far above a real LINE delivery
)

// inboundEvent is a webhook event plus the fields the SDK does not decode.
type inboundEvent struct {
	*linebot.Event
	selfMentions []mentionSpan
}

// mentionSpan locates an @mention of this bot in the message text.
type mentionSpan struct {
	Index  int  `json:"index"`
	Length int  `json:"length"`
	IsSelf bool `json:"isSelf"`
}

// webhookRouter serves one webhook path for every LINE channel instance. Each
// LINE channel signs its deliveries with its own channel secret, so the
// instance whose secret verifies the signature is the one the events are for.
type webhookRouter struct {
	mu           sync.RWMutex
	instances    map[string]*Channel // channel secret → channel
	routeHandled bool                // true after the first webhookRoute() call
}

var globalRouter = &webhookRouter{instances: make(map[string]*Channel)}

// register fails when another running instance uses the same LINE channel:
// deliveries could not be told apart, and one of the two would starve.
func (r *webhookRouter) register(ch *Channel) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if other, ok := r.instances[ch.cfg.ChannelSecret]; ok && other != ch {
		return errors.New("another running channel instance already uses this LINE channel")
	}
	r.instances[ch.cfg.ChannelSecret] = ch
	return nil
}

func (r *webhookRouter) unregister(ch *Channel) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.instances[ch.cfg.ChannelSecret] == ch {
		delete(r.instances, ch.cfg.ChannelSecret)
	}
}

// webhookRoute returns the path and handler on the first call and ("", nil)
// afterwards: http.ServeMux panics when a pattern is registered twice.
func (r *webhookRouter) webhookRoute() (string, http.Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.routeHandled {
		return "", nil
	}
	r.routeHandled = true
	return webhookPath, r
}

// ServeHTTP verifies a delivery, hands it to the matching instance and answers
// right away; the events are processed in the background.
func (r *webhookRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBodyBytes))
	if err != nil {
		slog.Warn("line: webhook body not readable", "error", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	ch, events, err := r.match(req, body)
	switch {
	case errors.Is(err, linebot.ErrInvalidSignature):
		slog.Warn("security.line_webhook_invalid_signature", "remote_addr", req.RemoteAddr)
		w.WriteHeader(http.StatusUnauthorized)
		return
	case err != nil:
		slog.Warn("line: webhook body not decodable", "error", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// One goroutine per delivery keeps its events in order.
	ch.spawn("webhook", func() {
		for _, ev := range events {
			ch.handleEvent(ev)
		}
	})
	w.WriteHeader(http.StatusOK)
}

// match finds the instance whose channel secret signed the body.
func (r *webhookRouter) match(req *http.Request, body []byte) (*Channel, []inboundEvent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for secret, ch := range r.instances {
		signed := &http.Request{Header: req.Header, Body: io.NopCloser(bytes.NewReader(body))}
		events, err := linebot.ParseRequest(secret, signed)
		if errors.Is(err, linebot.ErrInvalidSignature) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("parse events: %w", err)
		}
		return ch, withSelfMentions(events, body), nil
	}
	return nil, nil, linebot.ErrInvalidSignature
}

// withSelfMentions adds the mentions of the bot itself. The SDK drops the
// isSelf flag that tells them apart from mentions of other members.
func withSelfMentions(events []*linebot.Event, body []byte) []inboundEvent {
	var raw struct {
		Events []struct {
			Message struct {
				Mention struct {
					Mentionees []mentionSpan `json:"mentionees"`
				} `json:"mention"`
			} `json:"message"`
		} `json:"events"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		slog.Warn("line: mentions not decodable", "error", err)
	}

	out := make([]inboundEvent, 0, len(events))
	for i, ev := range events {
		if ev == nil {
			continue
		}
		in := inboundEvent{Event: ev}
		if i < len(raw.Events) {
			for _, m := range raw.Events[i].Message.Mention.Mentionees {
				if m.IsSelf {
					in.selfMentions = append(in.selfMentions, m)
				}
			}
		}
		out = append(out, in)
	}
	return out
}
