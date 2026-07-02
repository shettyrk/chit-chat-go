package common

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
)

func Env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func EnvBool(key string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func EnvInt(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func ListenAddr(defaultPort string) string {
	port := Env("PORT", defaultPort)
	if strings.HasPrefix(port, ":") {
		return port
	}
	return ":" + port
}

func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if value != nil {
		_ = json.NewEncoder(w).Encode(value)
	}
}

func ErrorJSON(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]string{"message": message, "error": message})
}

func DecodeJSON(r *http.Request, target any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func Health(w http.ResponseWriter, _ *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]string{"status": "UP"})
}

func MySQLDSN() string {
	if dsn := Env("MYSQL_DSN", ""); dsn != "" {
		return dsn
	}

	user := Env("SPRING_DATASOURCE_USERNAME", "root")
	password := Env("SPRING_DATASOURCE_PASSWORD", "root")
	jdbc := Env("SPRING_DATASOURCE_URL", "jdbc:mysql://localhost:3306/messaging?createDatabaseIfNotExist=true")

	addr := "localhost:3306"
	dbName := "messaging"
	trimmed := strings.TrimPrefix(jdbc, "jdbc:mysql://")
	withoutQuery, _, _ := strings.Cut(trimmed, "?")
	if host, db, ok := strings.Cut(withoutQuery, "/"); ok {
		addr = host
		if db != "" {
			dbName = db
		}
	}

	cfg := mysql.NewConfig()
	cfg.User = user
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.DBName = dbName
	cfg.ParseTime = true
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	return cfg.FormatDSN()
}

func OpenDB(ctx context.Context) (*sql.DB, error) {
	db, err := sql.Open("mysql", MySQLDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(30 * time.Minute)

	var lastErr error
	for i := 0; i < 30; i++ {
		if err = db.PingContext(ctx); err == nil {
			return db, nil
		}
		lastErr = err
		time.Sleep(2 * time.Second)
	}
	_ = db.Close()
	return nil, lastErr
}

func ExecSchema(ctx context.Context, db *sql.DB, statements ...string) error {
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func RedisClient() *redis.Client {
	addr := Env("REDIS_ADDR", "")
	if addr == "" {
		addr = Env("SPRING_DATA_REDIS_HOST", "localhost") + ":" + Env("SPRING_DATA_REDIS_PORT", "6379")
	}
	return redis.NewClient(&redis.Options{Addr: addr})
}

func JWTSecret() []byte {
	return []byte(Env("JWT_SECRET", "change-me-change-me-change-me-change-me"))
}

func IssueToken(userID int64, phone string) (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":   strconv.FormatInt(userID, 10),
		"phone": phone,
		"iat":   now.Unix(),
		"exp":   now.Add(24 * time.Hour).Unix(),
	})
	return token.SignedString(JWTSecret())
}

func VerifyToken(raw string) (string, error) {
	token, err := jwt.Parse(raw, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return JWTSecret(), nil
	})
	if err != nil || !token.Valid {
		return "", errors.New("invalid token")
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return "", errors.New("invalid claims")
	}
	subject, err := claims.GetSubject()
	if err != nil || subject == "" {
		return "", errors.New("missing subject")
	}
	return subject, nil
}

func NormalizePhone(value, defaultCountryCode string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", errors.New("phone number is required")
	}
	defaultCountryCode = normalizeCountryCode(defaultCountryCode)
	trimmed := strings.TrimSpace(value)
	digits := onlyDigits(trimmed)
	if digits == "" {
		return "", errors.New("phone number is invalid")
	}

	var normalized string
	switch {
	case strings.HasPrefix(trimmed, "+"):
		normalized = "+" + digits
	case strings.HasPrefix(trimmed, "00") && len(digits) > 2:
		normalized = "+" + digits[2:]
	case defaultCountryCode != "":
		countryDigits := strings.TrimPrefix(defaultCountryCode, "+")
		if strings.HasPrefix(digits, countryDigits) && len(digits) > 10 {
			normalized = "+" + digits
		} else {
			normalized = defaultCountryCode + digits
		}
	default:
		return "", errors.New("use an international phone number with country code")
	}

	if ok, _ := regexp.MatchString(`^\+[1-9]\d{7,14}$`, normalized); !ok {
		return "", errors.New("phone number must be in international format")
	}
	return normalized, nil
}

func normalizeCountryCode(value string) string {
	digits := onlyDigits(value)
	if digits == "" {
		return ""
	}
	return "+" + digits
}

func onlyDigits(value string) string {
	var builder strings.Builder
	for _, ch := range value {
		if ch >= '0' && ch <= '9' {
			builder.WriteRune(ch)
		}
	}
	return builder.String()
}

func WithCORS(next http.Handler) http.Handler {
	patterns := strings.Split(Env("CORS_ALLOWED_ORIGIN_PATTERNS", "http://localhost:*,http://127.0.0.1:*,http://192.168.*:*,http://172.*:*,http://10.*:*"), ",")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && originAllowed(origin, patterns) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Expose-Headers", "Authorization")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func originAllowed(origin string, patterns []string) bool {
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "*" || pattern == origin {
			return true
		}
		if strings.Contains(pattern, "*") {
			regex := "^" + regexp.QuoteMeta(pattern) + "$"
			regex = strings.ReplaceAll(regex, `\*`, ".*")
			if ok, _ := regexp.MatchString(regex, origin); ok {
				return true
			}
		}
	}
	return false
}

func MustURL(raw string) *url.URL {
	parsed, err := url.Parse(raw)
	if err != nil {
		log.Fatalf("invalid service URL %q: %v", raw, err)
	}
	return parsed
}

func RandomSixDigitCode() string {
	value, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "000000"
	}
	return fmt.Sprintf("%06d", value.Int64())
}
