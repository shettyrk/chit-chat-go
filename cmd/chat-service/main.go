package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"chitchat-go/internal/common"
)

type app struct {
	db *sql.DB
}

type chatView struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	Name      *string   `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	MemberIDs []int64   `json:"memberIds"`
}

func main() {
	ctx := context.Background()
	db, err := common.OpenDB(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if err := common.ExecSchema(ctx, db, `
CREATE TABLE IF NOT EXISTS chats (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  type VARCHAR(32) NOT NULL,
  name VARCHAR(255) NULL,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
)`, `
CREATE TABLE IF NOT EXISTS chat_members (
  chat_id BIGINT NOT NULL,
  user_id BIGINT NOT NULL,
  PRIMARY KEY(chat_id, user_id),
  INDEX idx_chat_members_user(user_id),
  CONSTRAINT fk_chat_members_chat FOREIGN KEY(chat_id) REFERENCES chats(id) ON DELETE CASCADE
)`); err != nil {
		log.Fatal(err)
	}

	a := &app{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("/actuator/health", common.Health)
	mux.HandleFunc("/api/chats", a.create)
	mux.HandleFunc("/api/chats/", a.chatRoutes)

	log.Printf("go chat-service listening on %s", common.ListenAddr("8082"))
	log.Fatal(http.ListenAndServe(common.ListenAddr("8082"), common.WithCORS(mux)))
}

func (a *app) create(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/chats" {
		common.ErrorJSON(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Type      string  `json:"type"`
		Name      *string `json:"name"`
		MemberIDs []int64 `json:"memberIds"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Type = strings.ToUpper(strings.TrimSpace(req.Type))
	if req.Type == "" {
		req.Type = "PRIVATE"
	}
	members := uniqueSorted(req.MemberIDs)
	if len(members) == 0 {
		common.ErrorJSON(w, http.StatusBadRequest, "memberIds are required")
		return
	}
	if req.Type == "PRIVATE" && len(members) == 2 {
		if existing, err := a.findPrivate(r.Context(), members); err == nil {
			common.WriteJSON(w, http.StatusOK, existing)
			return
		}
	}

	chat, err := a.insertChat(r.Context(), req.Type, req.Name, members)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not create chat")
		return
	}
	common.WriteJSON(w, http.StatusOK, chat)
}

func (a *app) chatRoutes(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/chats/"), "/")
	if len(parts) == 2 && parts[0] == "users" && r.Method == http.MethodGet {
		userID, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			common.ErrorJSON(w, http.StatusBadRequest, "invalid user id")
			return
		}
		a.byUser(w, r, userID)
		return
	}

	chatID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		common.ErrorJSON(w, http.StatusNotFound, "chat not found")
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		chat, err := a.getChat(r.Context(), chatID)
		if err != nil {
			common.ErrorJSON(w, http.StatusNotFound, "chat not found")
			return
		}
		common.WriteJSON(w, http.StatusOK, chat)
		return
	}
	if len(parts) == 3 && parts[1] == "members" && r.Method == http.MethodPost {
		userID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			common.ErrorJSON(w, http.StatusBadRequest, "invalid user id")
			return
		}
		_, _ = a.db.ExecContext(r.Context(), `INSERT IGNORE INTO chat_members(chat_id, user_id) VALUES (?, ?)`, chatID, userID)
		chat, err := a.getChat(r.Context(), chatID)
		if err != nil {
			common.ErrorJSON(w, http.StatusNotFound, "chat not found")
			return
		}
		common.WriteJSON(w, http.StatusOK, chat)
		return
	}
	common.ErrorJSON(w, http.StatusNotFound, "not found")
}

func (a *app) byUser(w http.ResponseWriter, r *http.Request, userID int64) {
	rows, err := a.db.QueryContext(r.Context(), `
SELECT c.id, c.type, c.name, c.created_at
FROM chats c
JOIN chat_members m ON m.chat_id = c.id
WHERE m.user_id = ?
ORDER BY c.id DESC`, userID)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not list chats")
		return
	}
	defer rows.Close()
	var chats []chatView
	for rows.Next() {
		chat, err := a.scanChat(r.Context(), rows)
		if err == nil {
			chats = append(chats, chat)
		}
	}
	common.WriteJSON(w, http.StatusOK, chats)
}

func (a *app) findPrivate(ctx context.Context, members []int64) (chatView, error) {
	if len(members) != 2 {
		return chatView{}, sql.ErrNoRows
	}
	row := a.db.QueryRowContext(ctx, `
SELECT c.id
FROM chats c
JOIN chat_members m ON m.chat_id = c.id
WHERE c.type = 'PRIVATE' AND m.user_id IN (?, ?)
GROUP BY c.id
HAVING COUNT(DISTINCT m.user_id) = 2
   AND (SELECT COUNT(*) FROM chat_members cm WHERE cm.chat_id = c.id) = 2
LIMIT 1`, members[0], members[1])
	var id int64
	if err := row.Scan(&id); err != nil {
		return chatView{}, err
	}
	return a.getChat(ctx, id)
}

func (a *app) insertChat(ctx context.Context, chatType string, name *string, members []int64) (chatView, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return chatView{}, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO chats(type, name) VALUES (?, ?)`, chatType, name)
	if err != nil {
		return chatView{}, err
	}
	id, _ := res.LastInsertId()
	for _, memberID := range members {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chat_members(chat_id, user_id) VALUES (?, ?)`, id, memberID); err != nil {
			return chatView{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return chatView{}, err
	}
	return a.getChat(ctx, id)
}

func (a *app) getChat(ctx context.Context, id int64) (chatView, error) {
	row := a.db.QueryRowContext(ctx, `SELECT id, type, name, created_at FROM chats WHERE id=?`, id)
	return a.scanChat(ctx, row)
}

type chatScanner interface {
	Scan(dest ...any) error
}

func (a *app) scanChat(ctx context.Context, row chatScanner) (chatView, error) {
	var chat chatView
	var name sql.NullString
	if err := row.Scan(&chat.ID, &chat.Type, &name, &chat.CreatedAt); err != nil {
		return chat, err
	}
	if name.Valid {
		chat.Name = &name.String
	}
	members, err := a.members(ctx, chat.ID)
	if err != nil {
		return chat, err
	}
	chat.MemberIDs = members
	return chat, nil
}

func (a *app) members(ctx context.Context, chatID int64) ([]int64, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT user_id FROM chat_members WHERE chat_id=? ORDER BY user_id`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []int64
	for rows.Next() {
		var memberID int64
		if rows.Scan(&memberID) == nil {
			members = append(members, memberID)
		}
	}
	if len(members) == 0 {
		return nil, errors.New("chat has no members")
	}
	return members, nil
}

func uniqueSorted(values []int64) []int64 {
	seen := map[int64]struct{}{}
	for _, value := range values {
		if value > 0 {
			seen[value] = struct{}{}
		}
	}
	result := make([]int64, 0, len(seen))
	for value := range seen {
		result = append(result, value)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}
