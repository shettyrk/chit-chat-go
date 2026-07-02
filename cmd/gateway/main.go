package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"chitchat-go/internal/common"
)

func main() {
	routes := []route{
		{prefixes: []string{"/api/users"}, target: common.MustURL(common.Env("USER_SERVICE_URL", "http://localhost:8081"))},
		{prefixes: []string{"/api/chats"}, target: common.MustURL(common.Env("CHAT_SERVICE_URL", "http://localhost:8082"))},
		{prefixes: []string{"/api/messages", "/api/media", "/ws"}, target: common.MustURL(common.Env("MESSAGE_SERVICE_URL", "http://localhost:8083"))},
		{prefixes: []string{"/api/presence"}, target: common.MustURL(common.Env("PRESENCE_SERVICE_URL", "http://localhost:8084"))},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/actuator/health", common.Health)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		for _, rt := range routes {
			for _, prefix := range rt.prefixes {
				if strings.HasPrefix(r.URL.Path, prefix) {
					proxy(rt.target).ServeHTTP(w, r)
					return
				}
			}
		}
		common.ErrorJSON(w, http.StatusNotFound, "route not found")
	})

	handler := common.WithCORS(authMiddleware(mux))
	log.Printf("go api-gateway listening on %s", common.ListenAddr("8080"))
	log.Fatal(http.ListenAndServe(common.ListenAddr("8080"), handler))
}

type route struct {
	prefixes []string
	target   *url.URL
}

func proxy(target *url.URL) http.Handler {
	rp := httputil.NewSingleHostReverseProxy(target)
	original := rp.Director
	rp.Director = func(r *http.Request) {
		original(r)
		r.Host = target.Host
		r.URL.Scheme = target.Scheme
		r.URL.Host = target.Host
	}
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		log.Printf("proxy error for %s: %v", target, err)
		common.ErrorJSON(w, http.StatusBadGateway, "upstream service unavailable")
	}
	return rp
}

func authMiddleware(next http.Handler) http.Handler {
	publicPrefixes := []string{
		"/api/users/login",
		"/api/users/register",
		"/api/users/otp/start",
		"/api/users/otp/verify",
		"/api/media/",
		"/actuator",
		"/ws",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions || isPublic(r.URL.Path, publicPrefixes) {
			next.ServeHTTP(w, r)
			return
		}

		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			common.ErrorJSON(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		userID, err := common.VerifyToken(strings.TrimPrefix(header, "Bearer "))
		if err != nil {
			common.ErrorJSON(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		r.Header.Set("X-User-Id", userID)
		next.ServeHTTP(w, r)
	})
}

func isPublic(path string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
