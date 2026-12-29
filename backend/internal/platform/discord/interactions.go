package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

const (
	maxInteractionBody = 64 << 10
	// maxSkewSeconds is how far a signed timestamp may be from this process's clock.
	maxSkewSeconds = 300

	typePing      = 1
	typeCommand   = 2
	typeComponent = 3

	respPong      = 1
	respMessage   = 4
	respUpdate    = 7
	flagEphemeral = 64
)

// InteractionKind says what the user did.
type InteractionKind uint8

const (
	KindCommand InteractionKind = iota + 1
	KindComponent
)

// Interaction is what a router needs to know. User is the person who acted: for a button it is the
// one who pressed it, never the author of the message that carries it.
type Interaction struct {
	Kind     InteractionKind
	User     id.DiscordUser
	Command  string
	CustomID string
}

// Button is a button under a reply.
type Button struct {
	CustomID string
	Label    string
	Danger   bool
}

// Reply is a private answer. Update replaces the message a button was pressed on instead of sending
// a new one; an update without buttons removes them.
type Reply struct {
	Title   string
	Lines   []string
	Buttons []Button
	Update  bool
}

// Router decides what an interaction does. It runs after the signature was verified.
type Router interface {
	Handle(ctx context.Context, in Interaction) Reply
}

type payload struct {
	Type int `json:"type"`
	Data struct {
		Name     string `json:"name"`
		CustomID string `json:"custom_id"`
	} `json:"data"`
	Member struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"member"`
	User struct {
		ID string `json:"id"`
	} `json:"user"`
}

// NewInteractionHandler serves Discord's interactions endpoint: it verifies the Ed25519 signature of
// every request (and that its timestamp is recent), answers PING, and hands commands and button
// presses to the router. Everything it answers is private to the caller and cannot ping anyone.
func NewInteractionHandler(publicKey ed25519.PublicKey, router Router, clk clock.Clock) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInteractionBody))
		if err != nil {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		if !verified(publicKey, r.Header.Get("X-Signature-Timestamp"), r.Header.Get("X-Signature-Ed25519"), raw, clk) {
			http.Error(w, "invalid request signature", http.StatusUnauthorized)
			return
		}
		var p payload
		if json.Unmarshal(raw, &p) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if p.Type == typePing {
			writeJSON(w, map[string]int{"type": respPong})
			return
		}
		in, ok := interactionOf(p)
		if !ok {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		reply, ok := run(r.Context(), router, in)
		if !ok {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, wireReply(reply))
	})
}

func verified(key ed25519.PublicKey, timestamp, signature string, body []byte, clk clock.Clock) bool {
	if len(key) != ed25519.PublicKeySize || timestamp == "" || signature == "" {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	if skew := int64(clk.Now())/1000 - ts; skew > maxSkewSeconds || skew < -maxSkewSeconds {
		return false
	}
	sig, err := hex.DecodeString(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(key, append([]byte(timestamp), body...), sig)
}

func interactionOf(p payload) (Interaction, bool) {
	uid := p.Member.User.ID
	if uid == "" {
		uid = p.User.ID
	}
	n, err := strconv.ParseUint(uid, 10, 64)
	if err != nil || n == 0 {
		return Interaction{}, false
	}
	in := Interaction{User: id.NewDiscordUser(n)}
	switch p.Type {
	case typeCommand:
		in.Kind, in.Command = KindCommand, p.Data.Name
		if in.Command == "" {
			return Interaction{}, false
		}
	case typeComponent:
		in.Kind, in.CustomID = KindComponent, p.Data.CustomID
		if in.CustomID == "" {
			return Interaction{}, false
		}
	default:
		return Interaction{}, false
	}
	return in, true
}

// run contains a router panic: the caller gets a generic failure, the log gets no payload.
func run(ctx context.Context, router Router, in Interaction) (reply Reply, ok bool) {
	defer func() {
		if recover() != nil {
			slog.Error("an interaction handler panicked")
			ok = false
		}
	}()
	return router.Handle(ctx, in), true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

type replyData struct {
	Embeds          []embed     `json:"embeds"`
	Components      []actionRow `json:"components"`
	AllowedMentions mentions    `json:"allowed_mentions"`
	Flags           int         `json:"flags,omitempty"`
}

type replyWire struct {
	Type int       `json:"type"`
	Data replyData `json:"data"`
}

func wireReply(r Reply) replyWire {
	d := replyData{Embeds: []embed{{Title: r.Title, Description: strings.Join(r.Lines, "\n\n")}},
		Components: []actionRow{}, AllowedMentions: mentions{Parse: []string{}}}
	// A row holds at most five buttons and a message at most five rows.
	const perRow, maxButtons = 5, 25
	buttons := r.Buttons
	if len(buttons) > maxButtons {
		buttons = buttons[:maxButtons]
	}
	rows := []actionRow{}
	for i, b := range buttons {
		if i%perRow == 0 {
			rows = append(rows, actionRow{Type: 1})
		}
		style := 1
		if b.Danger {
			style = 4
		}
		last := &rows[len(rows)-1]
		last.Components = append(last.Components, button{Type: 2, Style: style, Label: b.Label, CustomID: b.CustomID})
	}
	d.Components = rows
	if r.Update {
		return replyWire{Type: respUpdate, Data: d}
	}
	d.Flags = flagEphemeral
	return replyWire{Type: respMessage, Data: d}
}
