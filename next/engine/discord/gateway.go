package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type ResumeState struct {
	Session, URL string
	Seq          int64
}

type Message struct {
	checkpoint *ResumeState
	Webhook    string `json:"webhook_id"`
	Type       int    `json:"type"`
	ID         string `json:"id"`
	Channel    string `json:"channel_id"`
	Guild      string `json:"guild_id"`
	Content    string `json:"content"`
	Author     struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		Bot        bool   `json:"bot"`
		GlobalName string `json:"global_name"`
	} `json:"author"`
	Member struct {
		Nick  string   `json:"nick"`
		Roles []string `json:"roles"`
	} `json:"member"`
	Mentions    []Identity   `json:"mentions"`
	Roles       []string     `json:"mention_roles"`
	Referenced  *Message     `json:"referenced_message"`
	Attachments []Attachment `json:"attachments"`
	Embeds      []struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		URL         string `json:"url"`
	} `json:"embeds"`
	// Snapshots hold a forwarded message.
	Snapshots []struct {
		Message Message `json:"message"`
	} `json:"message_snapshots"`
	Stickers []struct {
		Name string `json:"name"`
	} `json:"sticker_items"`
	Poll *struct {
		Question struct {
			Text string `json:"text"`
		} `json:"question"`
	} `json:"poll"`
}

type Gateway struct {
	LoadResume func(context.Context) (ResumeState, error)
	// PrepareResume runs once at startup with saved state, before replay is received.
	PrepareResume    func(context.Context) error
	SaveResume       func(context.Context, ResumeState) error
	lastCheckpoint   time.Time
	checkpointUnsafe atomic.Bool
	Client           *Client
	URL, Bot         string
	Directory        *Directory
	Receive          func(context.Context, Message) error
	CatchUp          func(context.Context, string, func(context.Context, Message) error)
	// Observe receives the server events the gateway finds, one at a time in order, on a lane of its own that
	// never touches Receive. An event the lane has no room for, or that Observe fails on, is added to Lost.
	Observe       func(context.Context, ServerEvent) error
	Lost          *atomic.Int64
	messages      chan Message
	serverEvents  chan ServerEvent
	readyAt       time.Time
	catchupGuilds map[string]bool
}

type FatalClose struct {
	Code   int
	Reason string
}

func (e *FatalClose) Error() string {
	return fmt.Sprintf("Discord gateway closed (%d): %s", e.Code, e.Reason)
}

// Run reconnects with bounded backoff. Resume state lives across connections.
func (g *Gateway) Run(ctx context.Context) error {
	worker, cancel := context.WithCancel(ctx)
	defer cancel()
	g.messages = make(chan Message, 256)
	g.serverEvents = make(chan ServerEvent, 256)
	if g.Observe != nil {
		go func() {
			for {
				select {
				case <-worker.Done():
					return
				case event := <-g.serverEvents:
					if err := g.Observe(worker, event); err != nil && worker.Err() == nil {
						log.Printf("Discord server event %s lost (%d so far): %v", event.Body.EventType(), g.Lost.Add(1), err)
					}
				}
			}
		}()
	}
	go func() {
		retryDelays := [...]time.Duration{time.Second, 5 * time.Second, 15 * time.Second}
		for {
			select {
			case <-worker.Done():
				return
			case m := <-g.messages:
				if m.checkpoint != nil {
					if g.SaveResume != nil && !g.checkpointUnsafe.Load() {
						if err := g.SaveResume(worker, *m.checkpoint); err != nil {
							log.Printf("Discord checkpoint: %v", err)
						}
					}
					continue
				}
				for attempt := 0; ; attempt++ {
					err := g.Receive(worker, m)
					if worker.Err() != nil {
						return
					}
					if err == nil {
						break
					}
					if attempt == len(retryDelays) {
						g.checkpointUnsafe.Store(true)
						log.Printf("Discord input %s failed after retries; dropped: %v", m.ID, err)
						break
					}
					timer := time.NewTimer(retryDelays[attempt])
					select {
					case <-worker.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}
		}
	}()
	var session, resume string
	var seq int64
	if g.LoadResume != nil {
		state, err := g.LoadResume(ctx)
		if err != nil {
			return err
		}
		session, resume, seq = state.Session, state.URL, state.Seq
	}
	if session != "" && g.PrepareResume != nil {
		if err := g.PrepareResume(ctx); err != nil {
			log.Printf("Discord directory rebuild: %v", err)
		}
	}
	delay := 5 * time.Second
	for ctx.Err() == nil {
		g.readyAt = time.Time{}
		err := g.connect(ctx, &session, &resume, &seq)
		var fatal *FatalClose
		if errors.As(err, &fatal) {
			return fatal
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("Discord gateway: %s", strings.ReplaceAll(err.Error(), g.Client.Token, "[redacted]"))
		}
		if !g.readyAt.IsZero() && time.Since(g.readyAt) >= time.Minute {
			delay = 5 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, 5*time.Minute)
	}
	return ctx.Err()
}
func (g *Gateway) connect(ctx context.Context, session, resume *string, seq *int64) (result error) {
	defer func() {
		var close websocket.CloseError
		if !errors.As(result, &close) {
			return
		}
		code := int(close.Code)
		if code == 4007 || code == 4009 {
			*session = ""
			*resume = ""
			*seq = 0
		}
		if code == 4004 || (code >= 4010 && code <= 4014) {
			result = &FatalClose{Code: code, Reason: strings.ReplaceAll(close.Reason, g.Client.Token, "[redacted]")}
		}
	}()
	endpoint := g.URL
	if *resume != "" {
		endpoint = *resume
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("invalid Discord gateway")
	}
	q := u.Query()
	q.Set("v", "10")
	q.Set("encoding", "json")
	u.RawQuery = q.Encode()
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: g.Client.HTTP})
	if err != nil {
		return errors.New("Discord gateway unavailable")
	}
	// Dropping the socket preserves the Discord session for the next process.
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	write := func(op int, d any) error {
		data, e := json.Marshal(struct {
			Op   int `json:"op"`
			Data any `json:"d"`
		}{op, d})
		if e != nil {
			return e
		}
		return conn.Write(ctx, websocket.MessageText, data)
	}
	type packet struct {
		Op   int             `json:"op"`
		Data json.RawMessage `json:"d"`
		Seq  *int64          `json:"s"`
		Type string          `json:"t"`
	}
	read := func() (packet, error) {
		_, data, e := conn.Read(ctx)
		var p packet
		if e == nil {
			e = json.Unmarshal(data, &p)
		}
		return p, e
	}
	hello, err := read()
	if err != nil {
		return err
	}
	var h struct {
		Interval int `json:"heartbeat_interval"`
	}
	if hello.Op != 10 || json.Unmarshal(hello.Data, &h) != nil || h.Interval <= 0 {
		return errors.New("invalid Discord hello")
	}
	if *session != "" {
		err = write(6, map[string]any{"token": g.Client.Token, "session_id": *session, "seq": *seq})
	} else {
		err = write(2, map[string]any{"token": g.Client.Token, "intents": 1 | 2 | 512 | 4096 | 32768, "properties": map[string]string{"os": "linux", "browser": "dyna", "device": "dyna"}})
	}
	if err != nil {
		return err
	}
	packets := make(chan packet)
	failed := make(chan error, 1)
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for {
			p, e := read()
			if e != nil {
				failed <- e
				return
			}
			select {
			case packets <- p:
			case <-readCtx.Done():
				return
			}
		}
	}()
	timer := time.NewTimer(time.Duration(rand.Float64()*float64(h.Interval)) * time.Millisecond)
	defer timer.Stop()
	acked := true
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failed:
			return err
		case <-timer.C:
			if !acked {
				return errors.New("Discord heartbeat missed")
			}
			if err := write(1, *seq); err != nil {
				return err
			}
			acked = false
			timer.Reset(time.Duration(h.Interval) * time.Millisecond)
		case p := <-packets:
			// A dispatch at or below the sequence already seen is one Discord sent again.
			replayed := p.Seq != nil && *p.Seq <= *seq && p.Type != "READY"
			if p.Seq != nil && (*p.Seq > *seq || p.Type == "READY") {
				*seq = *p.Seq
			}
			switch p.Op {
			case 11:
				acked = true
			case 1:
				if err := write(1, *seq); err != nil {
					return err
				}
			case 7:
				return nil
			case 9:
				var resumable bool
				_ = json.Unmarshal(p.Data, &resumable)
				if !resumable {
					*session = ""
					*resume = ""
					*seq = 0
				}
				return errors.New("Discord session invalidated")
			case 0:
				if g.Directory != nil && !replayed {
					if event, found := g.Directory.serverEvent(p.Type, p.Data); found && g.Observe != nil {
						select {
						case g.serverEvents <- event:
						default:
							log.Printf("Discord server event lane full; dropped %s (%d so far)", event.Body.EventType(), g.Lost.Add(1))
						}
					}
					g.Directory.Apply(p.Type, p.Data)
				}
				switch p.Type {
				case "READY":
					var ready struct {
						Session string `json:"session_id"`
						URL     string `json:"resume_gateway_url"`
					}
					if json.Unmarshal(p.Data, &ready) != nil {
						return errors.New("invalid Discord ready")
					}
					g.readyAt = time.Now()
					g.catchupGuilds = map[string]bool{}
					*session = ready.Session
					*resume = ready.URL
				case "GUILD_CREATE":
					var guild struct {
						ID string `json:"id"`
					}
					if json.Unmarshal(p.Data, &guild) == nil && g.catchupGuilds != nil && !g.catchupGuilds[guild.ID] && g.CatchUp != nil {
						g.catchupGuilds[guild.ID] = true
						go g.CatchUp(ctx, guild.ID, func(ctx context.Context, m Message) error {
							if g.addressed(m) {
								return g.Receive(ctx, m)
							}
							return nil
						})
					}
				case "MESSAGE_CREATE":
					var m Message
					if json.Unmarshal(p.Data, &m) != nil {
						return errors.New("invalid Discord message")
					}
					if g.addressed(m) {
						select {
						case g.messages <- m:
						default:
							g.checkpointUnsafe.Store(true)
							log.Printf("Discord input buffer full; dropped message %s", m.ID)
						}
					}
				}
			}
			// Checkpoint on the intake lane, behind all prior messages. A crash may
			// replay a few already-delivered messages, but cannot skip queued input.
			if p.Op == 0 && g.SaveResume != nil && time.Since(g.lastCheckpoint) >= 3*time.Second {
				state := ResumeState{Session: *session, URL: *resume, Seq: *seq}
				select {
				case g.messages <- Message{checkpoint: &state}:
					g.lastCheckpoint = time.Now()
				default:
				}
			}
		}
	}
}

// mentionsOutsideCode reports whether text holds mention outside Markdown code and not escaped with a backslash.
// A backslash escapes the next character, a backtick included. A code span opens with a run of backticks and closes at
// the next run of exactly that length; one never closed is text.
func mentionsOutsideCode(text, mention string) bool {
	for i := 0; i < len(text); {
		if text[i] == '\\' {
			i += 2
			continue
		}
		if text[i] == '`' {
			run := backticks(text, i)
			end := -1
			for j := i + run; j < len(text); {
				if text[j] != '`' {
					j++
					continue
				}
				closing := backticks(text, j)
				if closing == run {
					end = j + closing
					break
				}
				j += closing
			}
			if end < 0 {
				i += run
			} else {
				i = end
			}
			continue
		}
		if strings.HasPrefix(text[i:], mention) {
			return true
		}
		i++
	}
	return false
}

// backticks counts the run of backticks that starts at i.
func backticks(text string, i int) int {
	n := 0
	for i+n < len(text) && text[i+n] == '`' {
		n++
	}
	return n
}

func (g *Gateway) addressed(m Message) bool {
	// Another bot's message is delivered only when it mentions or replies to us, so two bots cannot wake each other
	// by talking; the engine then drops it unless the channel's mapping accepts bots. A bot never opens a DM.
	if m.Author.ID == g.Bot || m.Webhook != "" || m.Type == 24 || (m.Author.Bot && m.Guild == "") {
		return false
	}
	addressed := false
	if m.Guild != "" {
		for _, mention := range m.Mentions {
			if mention.ID == g.Bot {
				addressed = true
			}
		}
		if g.Directory != nil {
			server, _ := g.Directory.Server(m.Guild)
			for _, role := range server.Roles {
				if role.Tags.Bot != g.Bot {
					continue
				}
				if slices.Contains(m.Roles, role.ID) {
					addressed = true
				}
				// Discord leaves mention_roles empty when the role is not mentionable, though the text still holds <@&id>.
				if mentionsOutsideCode(m.Content, "<@&"+role.ID+">") {
					addressed = true
				}
			}
		}
		if m.Referenced != nil && m.Referenced.Author.ID == g.Bot {
			addressed = true
		}
	} else if m.Guild == "" {
		addressed = true
	}

	return addressed
}
