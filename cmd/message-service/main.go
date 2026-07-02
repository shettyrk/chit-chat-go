package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"chitchat-go/internal/common"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/nats-io/nats.go"
)

type app struct {
	db       *sql.DB
	nats     *nats.Conn
	mediaDir string
	broker   *stompBroker
}

type messageView struct {
	ID           string    `json:"id"`
	ChatID       int64     `json:"chatId"`
	SenderID     int64     `json:"senderId"`
	RecipientIDs []int64   `json:"recipientIds,omitempty"`
	Content      string    `json:"content"`
	Type         string    `json:"type"`
	MediaURL     *string   `json:"mediaUrl"`
	Timestamp    time.Time `json:"timestamp"`
}

func main() {
	ctx := context.Background()
	db, err := common.OpenDB(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if err := common.ExecSchema(ctx, db, `
CREATE TABLE IF NOT EXISTS messages (
  id VARCHAR(64) PRIMARY KEY,
  chat_id BIGINT NOT NULL,
  sender_id BIGINT NOT NULL,
  content TEXT NULL,
  type VARCHAR(32) NOT NULL,
  media_url VARCHAR(1024) NULL,
  timestamp TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  INDEX idx_messages_chat_time(chat_id, timestamp)
)`, `
CREATE TABLE IF NOT EXISTS message_status (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  message_id VARCHAR(64) NOT NULL,
  user_id BIGINT NOT NULL,
  status VARCHAR(32) NOT NULL,
  updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  UNIQUE KEY uq_message_status(message_id, user_id)
)`); err != nil {
		log.Fatal(err)
	}

	nc, err := nats.Connect(common.Env("NATS_URL", nats.DefaultURL))
	if err != nil {
		log.Fatal(err)
	}
	a := &app{
		db:       db,
		nats:     nc,
		mediaDir: common.Env("MEDIA_DIR", common.Env("APP_MEDIA_DIR", "uploads")),
		broker:   newStompBroker(),
	}
	a.subscribeNATS()

	mux := http.NewServeMux()
	mux.HandleFunc("/actuator/health", common.Health)
	mux.HandleFunc("/api/messages", a.sendMessage)
	mux.HandleFunc("/api/messages/media", a.uploadMedia)
	mux.HandleFunc("/api/messages/", a.messageRoutes)
	mux.HandleFunc("/api/media/", a.serveMedia)
	mux.HandleFunc("/ws/websocket", a.rawWebSocket)
	mux.HandleFunc("/ws/info", a.sockJSInfo)
	mux.HandleFunc("/ws/", a.sockJSWebSocket)

	log.Printf("go message-service listening on %s", common.ListenAddr("8083"))
	log.Fatal(http.ListenAndServe(common.ListenAddr("8083"), common.WithCORS(mux)))
}

func (a *app) sendMessage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/messages" {
		common.ErrorJSON(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ChatID       int64   `json:"chatId"`
		SenderID     int64   `json:"senderId"`
		RecipientIDs []int64 `json:"recipientIds"`
		Content      string  `json:"content"`
		Type         string  `json:"type"`
		MediaURL     *string `json:"mediaUrl"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Type == "" {
		req.Type = "TEXT"
	}
	id := uuid.NewString()
	now := time.Now().UTC()
	_, err := a.db.ExecContext(r.Context(), `INSERT INTO messages(id, chat_id, sender_id, content, type, media_url, timestamp) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, req.ChatID, req.SenderID, req.Content, strings.ToUpper(req.Type), req.MediaURL, now)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not save message")
		return
	}
	for _, userID := range req.RecipientIDs {
		_, _ = a.db.ExecContext(r.Context(), `INSERT INTO message_status(message_id, user_id, status) VALUES (?, ?, 'SENT') ON DUPLICATE KEY UPDATE status='SENT'`, id, userID)
	}
	event := messageView{
		ID:           id,
		ChatID:       req.ChatID,
		SenderID:     req.SenderID,
		RecipientIDs: req.RecipientIDs,
		Content:      req.Content,
		Type:         strings.ToUpper(req.Type),
		MediaURL:     req.MediaURL,
		Timestamp:    now,
	}
	body, _ := json.Marshal(event)
	a.nats.Publish("chat.message.send", body)
	for _, userID := range req.RecipientIDs {
		a.nats.Publish("chat.message.receive."+strconv.FormatInt(userID, 10), body)
	}
	common.WriteJSON(w, http.StatusOK, event)
}

func (a *app) messageRoutes(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/messages/")
	if strings.HasPrefix(path, "chats/") && r.Method == http.MethodGet {
		chatID, err := strconv.ParseInt(strings.TrimPrefix(path, "chats/"), 10, 64)
		if err != nil {
			common.ErrorJSON(w, http.StatusBadRequest, "invalid chat id")
			return
		}
		a.history(w, r, chatID)
		return
	}
	parts := strings.Split(path, "/")
	if len(parts) == 2 && parts[1] == "status" && r.Method == http.MethodPatch {
		a.updateStatus(w, r, parts[0])
		return
	}
	common.ErrorJSON(w, http.StatusNotFound, "not found")
}

func (a *app) history(w http.ResponseWriter, r *http.Request, chatID int64) {
	rows, err := a.db.QueryContext(r.Context(), `SELECT id, chat_id, sender_id, content, type, media_url, timestamp FROM messages WHERE chat_id=? ORDER BY timestamp ASC`, chatID)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not load history")
		return
	}
	defer rows.Close()
	var messages []messageView
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err == nil {
			messages = append(messages, msg)
		}
	}
	common.WriteJSON(w, http.StatusOK, messages)
}

func (a *app) updateStatus(w http.ResponseWriter, r *http.Request, messageID string) {
	var req struct {
		ChatID int64  `json:"chatId"`
		UserID int64  `json:"userId"`
		Status string `json:"status"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Status == "" {
		req.Status = "READ"
	}
	res, err := a.db.ExecContext(r.Context(), `UPDATE message_status SET status=? WHERE message_id=? AND user_id=?`, strings.ToUpper(req.Status), messageID, req.UserID)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not update status")
		return
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		common.ErrorJSON(w, http.StatusNotFound, "message status not found")
		return
	}
	event := map[string]any{"messageId": messageID, "chatId": req.ChatID, "userId": req.UserID, "status": strings.ToUpper(req.Status)}
	body, _ := json.Marshal(event)
	a.nats.Publish("chat.read."+strconv.FormatInt(req.ChatID, 10), body)
	common.WriteJSON(w, http.StatusOK, map[string]any{"messageId": messageID, "status": strings.ToUpper(req.Status)})
}

func (a *app) uploadMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 100<<20)
	if err := r.ParseMultipartForm(100 << 20); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid multipart upload")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "file is required")
		return
	}
	defer file.Close()
	if err := os.MkdirAll(a.mediaDir, 0755); err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not create media directory")
		return
	}
	name := uuid.NewString() + "-" + cleanFileName(header.Filename)
	target := filepath.Join(a.mediaDir, name)
	out, err := os.Create(target)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not save upload")
		return
	}
	defer out.Close()
	if _, err := io.Copy(out, file); err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not save upload")
		return
	}
	common.WriteJSON(w, http.StatusOK, map[string]string{"url": "/api/media/" + name})
}

func (a *app) serveMedia(w http.ResponseWriter, r *http.Request) {
	name := cleanFileName(strings.TrimPrefix(r.URL.Path, "/api/media/"))
	if name == "" {
		common.ErrorJSON(w, http.StatusNotFound, "media not found")
		return
	}
	target := filepath.Join(a.mediaDir, name)
	if !strings.HasPrefix(filepath.Clean(target), filepath.Clean(a.mediaDir)) {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid file name")
		return
	}
	if contentType := mime.TypeByExtension(filepath.Ext(target)); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	http.ServeFile(w, r, target)
}

func (a *app) rawWebSocket(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	client := a.broker.newClient(func(frame string) error {
		return conn.WriteMessage(websocket.TextMessage, []byte(frame))
	})
	defer a.broker.removeClient(client)
	handleSTOMP(client, func() (string, error) {
		_, data, err := conn.ReadMessage()
		return string(data), err
	})
}

func (a *app) sockJSInfo(w http.ResponseWriter, _ *http.Request) {
	common.WriteJSON(w, http.StatusOK, map[string]any{
		"websocket":     true,
		"origins":       []string{"*:*"},
		"cookie_needed": false,
		"entropy":       time.Now().UnixNano(),
	})
}

func (a *app) sockJSWebSocket(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/websocket") {
		common.ErrorJSON(w, http.StatusNotFound, "sockjs transport not found")
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.WriteMessage(websocket.TextMessage, []byte("o"))
	client := a.broker.newClient(func(frame string) error {
		payload, _ := json.Marshal([]string{frame})
		return conn.WriteMessage(websocket.TextMessage, append([]byte("a"), payload...))
	})
	defer a.broker.removeClient(client)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var frames []string
		if err := json.Unmarshal(data, &frames); err != nil {
			continue
		}
		for _, raw := range frames {
			for _, frame := range splitFrames(raw) {
				if handleSTOMPFrame(client, frame) {
					return
				}
			}
		}
	}
}

func (a *app) subscribeNATS() {
	a.nats.Subscribe("chat.message.receive.*", func(msg *nats.Msg) {
		userID := msg.Subject[strings.LastIndex(msg.Subject, ".")+1:]
		a.broker.publish("/topic/messages/"+userID, string(msg.Data))
	})
	a.nats.Subscribe("chat.read.*", func(msg *nats.Msg) {
		chatID := msg.Subject[strings.LastIndex(msg.Subject, ".")+1:]
		a.broker.publish("/topic/read/"+chatID, string(msg.Data))
	})
	a.nats.Subscribe("chat.typing.*", func(msg *nats.Msg) {
		chatID := msg.Subject[strings.LastIndex(msg.Subject, ".")+1:]
		a.broker.publish("/topic/typing/"+chatID, string(msg.Data))
	})
	a.nats.Subscribe("user.status.update", func(msg *nats.Msg) {
		a.broker.publish("/topic/presence", string(msg.Data))
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMessage(row rowScanner) (messageView, error) {
	var msg messageView
	var content sql.NullString
	var mediaURL sql.NullString
	err := row.Scan(&msg.ID, &msg.ChatID, &msg.SenderID, &content, &msg.Type, &mediaURL, &msg.Timestamp)
	if content.Valid {
		msg.Content = content.String
	}
	if mediaURL.Valid {
		msg.MediaURL = &mediaURL.String
	}
	return msg, err
}

func cleanFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.ReplaceAll(name, "\\", "_"), "/", "_"))
	return strings.TrimSpace(name)
}

type stompBroker struct {
	mu     sync.RWMutex
	topics map[string]map[*stompClient]struct{}
}

type stompClient struct {
	broker *stompBroker
	mu     sync.Mutex
	send   func(string) error
	subs   map[string]string
}

func newStompBroker() *stompBroker {
	return &stompBroker{topics: map[string]map[*stompClient]struct{}{}}
}

func (b *stompBroker) newClient(send func(string) error) *stompClient {
	return &stompClient{broker: b, send: send, subs: map[string]string{}}
}

func (b *stompBroker) subscribe(client *stompClient, destination, subID string) {
	client.mu.Lock()
	client.subs[destination] = subID
	client.mu.Unlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.topics[destination] == nil {
		b.topics[destination] = map[*stompClient]struct{}{}
	}
	b.topics[destination][client] = struct{}{}
}

func (b *stompBroker) removeClient(client *stompClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for destination := range client.subs {
		delete(b.topics[destination], client)
		if len(b.topics[destination]) == 0 {
			delete(b.topics, destination)
		}
	}
}

func (b *stompBroker) publish(destination, payload string) {
	b.mu.RLock()
	clients := make([]*stompClient, 0, len(b.topics[destination]))
	for client := range b.topics[destination] {
		clients = append(clients, client)
	}
	b.mu.RUnlock()

	for _, client := range clients {
		client.mu.Lock()
		subID := client.subs[destination]
		_ = client.send(stompMessage(destination, subID, payload))
		client.mu.Unlock()
	}
}

func handleSTOMP(client *stompClient, recv func() (string, error)) {
	for {
		raw, err := recv()
		if err != nil {
			return
		}
		for _, frame := range splitFrames(raw) {
			if handleSTOMPFrame(client, frame) {
				return
			}
		}
	}
}

func handleSTOMPFrame(client *stompClient, frame string) bool {
	command, headers := parseFrame(frame)
	switch command {
	case "CONNECT", "STOMP":
		client.mu.Lock()
		_ = client.send("CONNECTED\nversion:1.2\nheart-beat:0,0\n\n\x00")
		client.mu.Unlock()
	case "SUBSCRIBE":
		destination := headers["destination"]
		if destination != "" {
			subID := headers["id"]
			if subID == "" {
				subID = uuid.NewString()
			}
			client.broker.subscribe(client, destination, subID)
		}
	case "DISCONNECT":
		return true
	}
	return false
}

func splitFrames(raw string) []string {
	chunks := strings.Split(raw, "\x00")
	frames := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		chunk = strings.TrimLeft(chunk, "\n\r")
		if strings.TrimSpace(chunk) != "" {
			frames = append(frames, chunk)
		}
	}
	return frames
}

func parseFrame(raw string) (string, map[string]string) {
	lines := strings.Split(raw, "\n")
	command := strings.TrimSpace(lines[0])
	headers := map[string]string{}
	for _, line := range lines[1:] {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if ok {
			headers[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return command, headers
}

func stompMessage(destination, subID, payload string) string {
	return "MESSAGE\nsubscription:" + subID + "\nmessage-id:" + uuid.NewString() + "\ndestination:" + destination + "\ncontent-type:application/json\n\n" + payload + "\x00"
}
