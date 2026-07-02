package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chitchat-go/internal/common"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

type app struct {
	db                 *sql.DB
	redis              *redis.Client
	defaultCountryCode string
	otpTTL             time.Duration
	otpResend          time.Duration
	otpMaxAttempts     int
	otpReturnCode      bool
}

type userView struct {
	ID            int64   `json:"id"`
	Name          string  `json:"name"`
	Phone         string  `json:"phone"`
	Status        string  `json:"status"`
	AvatarURL     *string `json:"avatarUrl"`
	PhoneVerified bool    `json:"phoneVerified"`
}

func main() {
	ctx := context.Background()
	db, err := common.OpenDB(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if err := common.ExecSchema(ctx, db, `
CREATE TABLE IF NOT EXISTS users (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  name VARCHAR(255) NOT NULL,
  phone VARCHAR(32) NOT NULL UNIQUE,
  password_hash VARCHAR(255) NULL,
  status VARCHAR(32) NOT NULL DEFAULT 'OFFLINE',
  avatar_url VARCHAR(512) NULL,
  phone_verified BOOLEAN NOT NULL DEFAULT FALSE,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
)`); err != nil {
		log.Fatal(err)
	}

	a := &app{
		db:                 db,
		redis:              common.RedisClient(),
		defaultCountryCode: common.Env("PHONE_DEFAULT_COUNTRY_CODE", "+91"),
		otpTTL:             time.Duration(common.EnvInt("OTP_TTL_SECONDS", 300)) * time.Second,
		otpResend:          time.Duration(common.EnvInt("OTP_RESEND_SECONDS", 30)) * time.Second,
		otpMaxAttempts:     common.EnvInt("OTP_MAX_ATTEMPTS", 5),
		otpReturnCode:      common.EnvBool("OTP_RETURN_CODE", false),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/actuator/health", common.Health)
	mux.HandleFunc("/api/users/otp/start", a.startOTP)
	mux.HandleFunc("/api/users/otp/verify", a.verifyOTP)
	mux.HandleFunc("/api/users/register", a.register)
	mux.HandleFunc("/api/users/login", a.login)
	mux.HandleFunc("/api/users/contacts/lookup", a.lookupContacts)
	mux.HandleFunc("/api/users", a.listUsers)
	mux.HandleFunc("/api/users/", a.userByID)

	log.Printf("go user-service listening on %s", common.ListenAddr("8081"))
	log.Fatal(http.ListenAndServe(common.ListenAddr("8081"), common.WithCORS(mux)))
}

func (a *app) startOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Phone string `json:"phone"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	phone, err := common.NormalizePhone(req.Phone, a.defaultCountryCode)
	if err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	result, err := a.createOTP(r.Context(), phone)
	if err != nil {
		common.ErrorJSON(w, http.StatusTooManyRequests, err.Error())
		return
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{
		"phone":            phone,
		"expiresInSeconds": int(a.otpTTL.Seconds()),
		"devCode":          result,
	})
}

func (a *app) verifyOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Phone string `json:"phone"`
		Code  string `json:"code"`
		Name  string `json:"name"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	phone, err := common.NormalizePhone(req.Phone, a.defaultCountryCode)
	if err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.checkOTP(r.Context(), phone, req.Code); err != nil {
		status := http.StatusUnauthorized
		if strings.Contains(err.Error(), "too many") {
			status = http.StatusTooManyRequests
		}
		common.ErrorJSON(w, status, err.Error())
		return
	}

	user, err := a.findByPhone(r.Context(), phone)
	if errors.Is(err, sql.ErrNoRows) && req.Phone != phone {
		user, err = a.findByPhone(r.Context(), strings.TrimSpace(req.Phone))
	}
	if errors.Is(err, sql.ErrNoRows) {
		name := displayName(req.Name, phone)
		res, err := a.db.ExecContext(r.Context(), `INSERT INTO users(name, phone, phone_verified, status) VALUES (?, ?, TRUE, 'OFFLINE')`, name, phone)
		if err != nil {
			common.ErrorJSON(w, http.StatusInternalServerError, "could not create user")
			return
		}
		id, _ := res.LastInsertId()
		user, err = a.getUser(r.Context(), id)
	}
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not load user")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name != "" || user.Phone != phone || !user.PhoneVerified {
		if name == "" {
			name = user.Name
		}
		if _, err := a.db.ExecContext(r.Context(), `UPDATE users SET name=?, phone=?, phone_verified=TRUE WHERE id=?`, name, phone, user.ID); err != nil {
			common.ErrorJSON(w, http.StatusInternalServerError, "could not update user")
			return
		}
		user, _ = a.getUser(r.Context(), user.ID)
	}
	a.writeSession(w, user)
}

func (a *app) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Name     string `json:"name"`
		Phone    string `json:"phone"`
		Password string `json:"password"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Password) == "" {
		common.ErrorJSON(w, http.StatusBadRequest, "password is required")
		return
	}
	phone, err := common.NormalizePhone(req.Phone, a.defaultCountryCode)
	if err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	res, err := a.db.ExecContext(r.Context(), `INSERT INTO users(name, phone, password_hash, status) VALUES (?, ?, ?, 'OFFLINE')`, displayName(req.Name, phone), phone, string(hash))
	if err != nil {
		common.ErrorJSON(w, http.StatusConflict, "phone is already registered")
		return
	}
	id, _ := res.LastInsertId()
	user, _ := a.getUser(r.Context(), id)
	common.WriteJSON(w, http.StatusOK, user)
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Phone    string `json:"phone"`
		Password string `json:"password"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	phone, err := common.NormalizePhone(req.Phone, a.defaultCountryCode)
	if err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	user, hash, err := a.findUserAndHash(r.Context(), phone)
	if errors.Is(err, sql.ErrNoRows) && req.Phone != phone {
		user, hash, err = a.findUserAndHash(r.Context(), strings.TrimSpace(req.Phone))
	}
	if err != nil || hash == nil || bcrypt.CompareHashAndPassword([]byte(*hash), []byte(req.Password)) != nil {
		common.ErrorJSON(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	a.writeSession(w, user)
}

func (a *app) lookupContacts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Phones []string `json:"phones"`
	}
	if err := common.DecodeJSON(r, &req); err != nil {
		common.ErrorJSON(w, http.StatusBadRequest, "invalid request body")
		return
	}
	seen := map[string]struct{}{}
	for _, raw := range req.Phones {
		if phone, err := common.NormalizePhone(raw, a.defaultCountryCode); err == nil {
			seen[phone] = struct{}{}
		}
	}
	if len(seen) == 0 {
		common.WriteJSON(w, http.StatusOK, []userView{})
		return
	}
	currentUserID, _ := strconv.ParseInt(r.Header.Get("X-User-Id"), 10, 64)
	users := make([]userView, 0, len(seen))
	for phone := range seen {
		user, err := a.findByPhone(r.Context(), phone)
		if err == nil && user.ID != currentUserID {
			users = append(users, user)
		}
	}
	common.WriteJSON(w, http.StatusOK, users)
}

func (a *app) listUsers(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/users" {
		common.ErrorJSON(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		common.ErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `SELECT id, name, phone, status, avatar_url, phone_verified FROM users ORDER BY id`)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not list users")
		return
	}
	defer rows.Close()
	var users []userView
	for rows.Next() {
		user, err := scanUser(rows)
		if err == nil {
			users = append(users, user)
		}
	}
	common.WriteJSON(w, http.StatusOK, users)
}

func (a *app) userByID(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/users/"), "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		common.ErrorJSON(w, http.StatusNotFound, "user not found")
		return
	}
	if len(parts) == 2 && parts[1] == "status" && r.Method == http.MethodPatch {
		var body struct {
			Status string `json:"status"`
		}
		_ = common.DecodeJSON(r, &body)
		if body.Status == "" {
			body.Status = "OFFLINE"
		}
		if _, err := a.db.ExecContext(r.Context(), `UPDATE users SET status=? WHERE id=?`, body.Status, id); err != nil {
			common.ErrorJSON(w, http.StatusInternalServerError, "could not update status")
			return
		}
		user, err := a.getUser(r.Context(), id)
		if err != nil {
			common.ErrorJSON(w, http.StatusNotFound, "user not found")
			return
		}
		common.WriteJSON(w, http.StatusOK, user)
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		user, err := a.getUser(r.Context(), id)
		if err != nil {
			common.ErrorJSON(w, http.StatusNotFound, "user not found")
			return
		}
		common.WriteJSON(w, http.StatusOK, user)
		return
	}
	common.ErrorJSON(w, http.StatusNotFound, "not found")
}

func (a *app) createOTP(ctx context.Context, phone string) (*string, error) {
	ok, err := a.redis.SetNX(ctx, "otp:cooldown:"+phone, "1", a.otpResend).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("wait before requesting another code")
	}
	code := common.RandomSixDigitCode()
	hash, _ := bcrypt.GenerateFromPassword([]byte(code), bcrypt.DefaultCost)
	a.redis.Set(ctx, "otp:code:"+phone, string(hash), a.otpTTL)
	a.redis.Del(ctx, "otp:attempts:"+phone)
	if a.otpReturnCode {
		log.Printf("development OTP for %s is %s", phone, code)
		return &code, nil
	}
	log.Printf("OTP challenge created for %s", phone)
	return nil, nil
}

func (a *app) checkOTP(ctx context.Context, phone, code string) error {
	if ok, _ := regexpOTP(code); !ok {
		return errors.New("invalid OTP")
	}
	hash, err := a.redis.Get(ctx, "otp:code:"+phone).Result()
	if err != nil {
		return errors.New("OTP expired or invalid")
	}
	attempts, _ := a.redis.Incr(ctx, "otp:attempts:"+phone).Result()
	if attempts == 1 {
		a.redis.Expire(ctx, "otp:attempts:"+phone, a.otpTTL)
	}
	if int(attempts) > a.otpMaxAttempts {
		a.clearOTP(ctx, phone)
		return errors.New("too many OTP attempts")
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(code)) != nil {
		return errors.New("invalid OTP")
	}
	a.clearOTP(ctx, phone)
	return nil
}

func regexpOTP(code string) (bool, error) {
	if len(code) < 4 || len(code) > 8 {
		return false, nil
	}
	for _, ch := range code {
		if ch < '0' || ch > '9' {
			return false, nil
		}
	}
	return true, nil
}

func (a *app) clearOTP(ctx context.Context, phone string) {
	a.redis.Del(ctx, "otp:code:"+phone, "otp:attempts:"+phone, "otp:cooldown:"+phone)
}

func (a *app) writeSession(w http.ResponseWriter, user userView) {
	token, err := common.IssueToken(user.ID, user.Phone)
	if err != nil {
		common.ErrorJSON(w, http.StatusInternalServerError, "could not create token")
		return
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"token": token, "user": user})
}

func displayName(name, phone string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	if len(phone) > 4 {
		return "User " + phone[len(phone)-4:]
	}
	return "User " + phone
}

func (a *app) getUser(ctx context.Context, id int64) (userView, error) {
	row := a.db.QueryRowContext(ctx, `SELECT id, name, phone, status, avatar_url, phone_verified FROM users WHERE id=?`, id)
	return scanUser(row)
}

func (a *app) findByPhone(ctx context.Context, phone string) (userView, error) {
	row := a.db.QueryRowContext(ctx, `SELECT id, name, phone, status, avatar_url, phone_verified FROM users WHERE phone=?`, phone)
	return scanUser(row)
}

func (a *app) findUserAndHash(ctx context.Context, phone string) (userView, *string, error) {
	var user userView
	var avatar sql.NullString
	var hash sql.NullString
	err := a.db.QueryRowContext(ctx, `SELECT id, name, phone, status, avatar_url, phone_verified, password_hash FROM users WHERE phone=?`, phone).
		Scan(&user.ID, &user.Name, &user.Phone, &user.Status, &avatar, &user.PhoneVerified, &hash)
	if avatar.Valid {
		user.AvatarURL = &avatar.String
	}
	if hash.Valid {
		return user, &hash.String, err
	}
	return user, nil, err
}

type scanner interface {
	Scan(dest ...any) error
}

func scanUser(row scanner) (userView, error) {
	var user userView
	var avatar sql.NullString
	err := row.Scan(&user.ID, &user.Name, &user.Phone, &user.Status, &avatar, &user.PhoneVerified)
	if avatar.Valid {
		user.AvatarURL = &avatar.String
	}
	return user, err
}
