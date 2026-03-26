package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ─── JSON-RPC 2.0 types ───────────────────────────────────────────────────────

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	ID      *int            `json:"id,omitempty"`
}

type Response struct {
	JSONRPC string      `json:"jsonrpc"`
	Result  interface{} `json:"result,omitempty"`
	Error   *RPCError   `json:"error,omitempty"`
	ID      *int        `json:"id,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type Notification struct {
	JSONRPC string      `json:"jsonrpc"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
}

// ─── FastClaw plugin param types ──────────────────────────────────────────────

type InitializeParams struct {
	Config json.RawMessage `json:"config"`
}

type ChannelSendParams struct {
	ChatID string `json:"chatId"`
	Text   string `json:"text"`
}

// InboundMessageParams matches FastClaw's expected notification payload.
type InboundMessageParams struct {
	Channel    string `json:"channel"`
	ChatID     string `json:"chatId"`
	UserID     string `json:"userId"`
	Text       string `json:"text"`
	PeerKind   string `json:"peerKind,omitempty"`
	SenderName string `json:"senderName,omitempty"`
}

// ─── Plugin config (set from plugin "entries" in fastclaw.json) ───────────────

type Config struct {
	ServerURL string `json:"serverUrl"`
	Token     string `json:"token"`
	ChannelID string `json:"channelId"` // optional: restrict to one channel
}

// ─── Mattermost WebSocket event types ────────────────────────────────────────

type mmWSEvent struct {
	Event    string          `json:"event"`
	Data     json.RawMessage `json:"data"`
	SeqReply int             `json:"seq_reply"`
}

type mmPostedData struct {
	Post        string `json:"post"`
	SenderName  string `json:"sender_name"`
	ChannelType string `json:"channel_type"`
}

type mmPost struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	UserID    string `json:"user_id"`
	Message   string `json:"message"`
}

type mmUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// ─── Global state ─────────────────────────────────────────────────────────────

var (
	cfg       Config
	botUserID string

	writeMu sync.Mutex
	stdout  = bufio.NewWriter(os.Stdout)

	cancelFn context.CancelFunc
)

// ─── Output helpers ───────────────────────────────────────────────────────────

func emit(v interface{}) {
	writeMu.Lock()
	defer writeMu.Unlock()
	_ = json.NewEncoder(stdout).Encode(v)
	_ = stdout.Flush()
}

func respond(id *int, result interface{}) {
	emit(Response{JSONRPC: "2.0", Result: result, ID: id})
}

func respondErr(id *int, code int, msg string) {
	emit(Response{JSONRPC: "2.0", Error: &RPCError{Code: code, Message: msg}, ID: id})
}

func notify(method string, params interface{}) {
	emit(Notification{JSONRPC: "2.0", Method: method, Params: params})
}

// ─── Mattermost REST helpers ──────────────────────────────────────────────────

func mmRequest(method, path string, body interface{}) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, cfg.ServerURL+"/api/v4"+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

func getMe() (mmUser, error) {
	resp, err := mmRequest("GET", "/users/me", nil)
	if err != nil {
		return mmUser{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return mmUser{}, fmt.Errorf("status %d: %s", resp.StatusCode, b)
	}
	var u mmUser
	return u, json.NewDecoder(resp.Body).Decode(&u)
}

func postMessage(channelID, text string) error {
	body := map[string]string{"channel_id": channelID, "message": text}
	resp, err := mmRequest("POST", "/posts", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("mattermost returned %d: %s", resp.StatusCode, b)
	}
	return nil
}

// ─── Mattermost WebSocket listener ───────────────────────────────────────────

func listenWebSocket(ctx context.Context) {
	wsURL := httpToWS(cfg.ServerURL) + "/api/v4/websocket"
	for {
		if ctx.Err() != nil {
			return
		}
		if err := connectAndListen(ctx, wsURL); err != nil {
			slog.Error("mattermost ws disconnected", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
			slog.Info("mattermost ws reconnecting...")
		}
	}
}

func httpToWS(u string) string {
	if strings.HasPrefix(u, "https://") {
		return "wss://" + u[8:]
	}
	if strings.HasPrefix(u, "http://") {
		return "ws://" + u[7:]
	}
	return u
}

func connectAndListen(ctx context.Context, wsURL string) error {
	dialer := websocket.DefaultDialer
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("dial %s: %w", wsURL, err)
	}
	defer conn.Close()

	// Mattermost WebSocket auth challenge
	authMsg := map[string]interface{}{
		"seq":    1,
		"action": "authentication_challenge",
		"data":   map[string]string{"token": cfg.Token},
	}
	if err := conn.WriteJSON(authMsg); err != nil {
		return fmt.Errorf("auth challenge: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		for {
			var event mmWSEvent
			if err := conn.ReadJSON(&event); err != nil {
				done <- err
				return
			}
			handleMMEvent(event)
		}
	}()

	select {
	case <-ctx.Done():
		_ = conn.WriteMessage(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		)
		return nil
	case err := <-done:
		return err
	}
}

func handleMMEvent(event mmWSEvent) {
	if event.Event != "posted" {
		return
	}

	var postData mmPostedData
	if err := json.Unmarshal(event.Data, &postData); err != nil {
		slog.Error("parse posted data", "err", err)
		return
	}

	// "post" field is a JSON string nested inside the event
	var post mmPost
	if err := json.Unmarshal([]byte(postData.Post), &post); err != nil {
		slog.Error("parse post", "err", err)
		return
	}

	// Ignore bot's own messages
	if post.UserID == botUserID {
		return
	}

	// Optional channel filter
	if cfg.ChannelID != "" && post.ChannelID != cfg.ChannelID {
		return
	}

	// Always route as "dm" so FastClaw responds to every message without
	// requiring a @mention. Mattermost bots are dedicated — no multi-bot
	// group-mention logic needed.
	notify("message.inbound", InboundMessageParams{
		Channel:    "mattermost",
		ChatID:     post.ChannelID,
		UserID:     post.UserID,
		Text:       post.Message,
		PeerKind:   "dm",
		SenderName: strings.TrimPrefix(postData.SenderName, "@"),
	})
}

// ─── RPC handlers ─────────────────────────────────────────────────────────────

func handleInitialize(id *int, raw json.RawMessage) {
	var p InitializeParams
	if err := json.Unmarshal(raw, &p); err != nil {
		respondErr(id, -32602, "invalid params: "+err.Error())
		return
	}
	if err := json.Unmarshal(p.Config, &cfg); err != nil {
		respondErr(id, -32602, "invalid config: "+err.Error())
		return
	}
	if cfg.ServerURL == "" || cfg.Token == "" {
		respondErr(id, -32602, "serverUrl and token are required")
		return
	}

	// Verify connectivity and resolve bot user ID
	user, err := getMe()
	if err != nil {
		respondErr(id, -32603, "cannot reach Mattermost: "+err.Error())
		return
	}
	botUserID = user.ID
	slog.Info("mattermost plugin initialized", "botUser", user.Username, "server", cfg.ServerURL)

	ctx, cancel := context.WithCancel(context.Background())
	cancelFn = cancel
	go listenWebSocket(ctx)

	respond(id, map[string]string{"status": "ok"})
}

func handleChannelSend(id *int, raw json.RawMessage) {
	var p ChannelSendParams
	if err := json.Unmarshal(raw, &p); err != nil {
		respondErr(id, -32602, "invalid params: "+err.Error())
		return
	}
	if err := postMessage(p.ChatID, p.Text); err != nil {
		respondErr(id, -32603, err.Error())
		return
	}
	respond(id, map[string]string{"status": "ok"})
}

// ─── Main loop ────────────────────────────────────────────────────────────────

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			emit(Response{
				JSONRPC: "2.0",
				Error:   &RPCError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}

		switch req.Method {
		case "initialize":
			handleInitialize(req.ID, req.Params)
		case "channel.send":
			handleChannelSend(req.ID, req.Params)
		case "shutdown":
			if cancelFn != nil {
				cancelFn()
			}
			respond(req.ID, map[string]string{"status": "ok"})
			return
		default:
			respondErr(req.ID, -32601, "unknown method: "+req.Method)
		}
	}

	if err := scanner.Err(); err != nil {
		slog.Error("stdin scanner error", "err", err)
	}
}
