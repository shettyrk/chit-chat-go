package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chitchat-go/internal/common"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
)

type app struct {
	redis *redis.Client
	nats  *nats.Conn
}

type presenceEvent struct {
	UserID    int64     `json:"userId"`
	Status    string    `json:"status"`
	Timestamp time.Time `json:"timestamp"`
}

type typingEvent struct {
	ChatID int64 `json:"chatId"`
	UserID int64 `json:"userId"`
	Typing bool  `json:"typing"`
}

func main() {
	nc, err := nats.Connect(common.Env("NATS_URL", nats.DefaultURL))
	if err != nil {
		log.Fatal(err)
	}
	a := &app{redis: common.RedisClient(), nats: nc}

	mux := http.NewServeMux()
	mux.HandleFunc("/actuator/health", common.Health)
	mux.HandleFunc("/api/presence/typing", a.typing)
	mux.HandleFunc("/api/presence/", a.presenceRoutes)

	log.Printf("go presence-service listening on %s", common.ListenAddr("8084"))
	log.Fatal(http.ListenAndServe(common.ListenAddr("8084"), common.WithCORS(mux)))
}

func (a *app) presenceRoutes(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/presence/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		common.ErrorJSON(w, http.StatusNotFound, "not found")
		return
	}
	userID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid user id")
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		status, err := a.redis.Get(r.Context(), "presence:"+strconv.FormatInt(userID, 10)).Result()
		if err == redis.Nil {
			status = "OFFLINE"
		} else if err != nil {
			common.ErrorJSON(w, http.StatusInternalServerError, "could not read presence")
			return
		}
		common.WriteJSON(w, http.StatusOK, map[string]string{"userId": strconv.FormatInt(userID, 10), "status": status})
		return
	}
	if len(parts) == 2 && r.Method == http.MethodPost {
		switch parts[1] {
		case "online":
			a.update(w, r, userID, "ONLINE")
			return
		case "offline":
			a.update(w, r, userID, "OFFLINE")
			return
		}
	}
	common.ErrorJSON(w, http.StatusNotFound, "not found")
}

func (a *app) update(w http.ResponseWriter, r *http.Request, userID int64, status string) {
	ctx := r.Context()
	_ = a.redis.Set(ctx, "presence:"+strconv.FormatInt(userID, 10), status, 5*time.Minute).Err()
	event := presenceEvent{UserID: userID, Status: status, Timestamp: time.Now().UTC()}
	body, _ := json.Marshal(event)
	a.nats.Publish("user.status.update", body)
	common.WriteJSON(w, http.StatusOK, event)
}

func (a *app) typing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var event typingEvent
	if err := common.DecodeJSON(r, &event); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	body, _ := json.Marshal(event)
	a.nats.Publish("chat.typing."+strconv.FormatInt(event.ChatID, 10), body)
	common.WriteJSON(w, http.StatusOK, event)
}

var _ = context.Background
