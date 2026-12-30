package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TinyLittleWheatley/balerss/internal/bale"
	"github.com/TinyLittleWheatley/balerss/internal/rss"
)

// ChatFetcher is the subset of bale.Client used by the HTTP server.
type ChatFetcher interface {
	LoadChat(ctx context.Context, uid int32, peerHint string, limit int32) (*bale.ChatHistory, error)
	GetFileURL(ctx context.Context, fileID, accessHash int64, storageVersion int32) (string, error)
}

// Config configures the RSS HTTP server.
type Config struct {
	DefaultLimit int32
	MaxLimit     int32
	CacheTTL     time.Duration
	BaseURL      string
	Logger       *slog.Logger
}

type cacheEntry struct {
	xml       []byte
	expiresAt time.Time
}

// Server serves RSS 2.0 feeds for Bale chats over HTTP.
type Server struct {
	fetcher ChatFetcher
	cfg     Config
	mux     *http.ServeMux

	cacheMu sync.RWMutex
	cache   map[string]cacheEntry
}

// New creates a new HTTP Server.
func New(fetcher ChatFetcher, cfg Config) *Server {
	if cfg.DefaultLimit <= 0 {
		cfg.DefaultLimit = 50
	}
	if cfg.MaxLimit <= 0 {
		cfg.MaxLimit = 200
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	s := &Server{
		fetcher: fetcher,
		cfg:     cfg,
		mux:     http.NewServeMux(),
		cache:   make(map[string]cacheEntry),
	}

	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /media", s.handleMedia)
	s.mux.HandleFunc("GET /rss/{uid}", s.handleFeedPath)
	s.mux.HandleFunc("GET /feed/{uid}", s.handleFeedPath)
	s.mux.HandleFunc("GET /rss", s.handleFeedQuery)
	s.mux.HandleFunc("GET /feed", s.handleFeedQuery)
	s.mux.HandleFunc("GET /", s.handleRoot)

	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("uid") == "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("missing required query parameter: uid\nusage: /?uid=<bale_uid>&limit=50\n"))
		return
	}
	s.serveFeed(w, r, r.URL.Query().Get("uid"))
}

func (s *Server) handleFeedQuery(w http.ResponseWriter, r *http.Request) {
	uidStr := r.URL.Query().Get("uid")
	if uidStr == "" {
		http.Error(w, "missing required query parameter: uid", http.StatusBadRequest)
		return
	}
	s.serveFeed(w, r, uidStr)
}

func (s *Server) handleFeedPath(w http.ResponseWriter, r *http.Request) {
	uidStr := r.PathValue("uid")
	if uidStr == "" {
		uidStr = r.URL.Query().Get("uid")
	}
	s.serveFeed(w, r, uidStr)
}

func (s *Server) serveFeed(w http.ResponseWriter, r *http.Request, uidStr string) {
	uid64, err := strconv.ParseInt(strings.TrimSpace(uidStr), 10, 32)
	if err != nil || uid64 <= 0 {
		http.Error(w, fmt.Sprintf("invalid uid %q: must be a positive 32-bit integer", uidStr), http.StatusBadRequest)
		return
	}
	uid := int32(uid64)

	q := r.URL.Query()
	limit := s.cfg.DefaultLimit
	if limitStr := strings.TrimSpace(q.Get("limit")); limitStr != "" {
		parsed, err := strconv.ParseInt(limitStr, 10, 32)
		if err != nil || parsed <= 0 {
			http.Error(w, fmt.Sprintf("invalid limit %q: must be a positive integer", limitStr), http.StatusBadRequest)
			return
		}
		limit = int32(parsed)
		if limit > s.cfg.MaxLimit {
			limit = s.cfg.MaxLimit
		}
	}

	peerHint := strings.TrimSpace(q.Get("type"))
	noCache := q.Get("nocache") == "1" || strings.EqualFold(q.Get("nocache"), "true")

	baseURL := s.resolveBaseURL(r)
	selfURL := baseURL + r.URL.RequestURI()
	cacheKey := fmt.Sprintf("%d|%s|%d|%s", uid, strings.ToLower(peerHint), limit, selfURL)

	if !noCache && s.cfg.CacheTTL > 0 {
		if data, ok := s.getCache(cacheKey); ok {
			writeRSS(w, data)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	chat, err := s.fetcher.LoadChat(ctx, uid, peerHint, limit)
	if err != nil {
		s.cfg.Logger.Error("failed to load bale chat", "uid", uid, "error", err)
		if errors.Is(err, bale.ErrPeerNotFound) {
			http.Error(w, fmt.Sprintf("chat not found for uid %d", uid), http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("failed to fetch chat from Bale: %v", err), http.StatusBadGateway)
		return
	}

	xmlBytes, err := rss.Build(chat, rss.Options{
		SelfURL: selfURL,
		BaseURL: baseURL,
	})
	if err != nil {
		s.cfg.Logger.Error("failed to render rss", "uid", uid, "error", err)
		http.Error(w, "failed to render RSS feed", http.StatusInternalServerError)
		return
	}

	if s.cfg.CacheTTL > 0 {
		s.setCache(cacheKey, xmlBytes)
	}
	writeRSS(w, xmlBytes)
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fileID, err := strconv.ParseInt(strings.TrimSpace(q.Get("file_id")), 10, 64)
	if err != nil || fileID == 0 {
		http.Error(w, "missing or invalid file_id", http.StatusBadRequest)
		return
	}
	accessHash, err := strconv.ParseInt(strings.TrimSpace(q.Get("access_hash")), 10, 64)
	if err != nil {
		http.Error(w, "missing or invalid access_hash", http.StatusBadRequest)
		return
	}
	var version int32
	if vStr := strings.TrimSpace(q.Get("v")); vStr != "" {
		v64, err := strconv.ParseInt(vStr, 10, 32)
		if err != nil {
			http.Error(w, "invalid v parameter", http.StatusBadRequest)
			return
		}
		version = int32(v64)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	targetURL, err := s.fetcher.GetFileURL(ctx, fileID, accessHash, version)
	if err != nil {
		s.cfg.Logger.Error("failed to resolve media url", "file_id", fileID, "error", err)
		http.Error(w, fmt.Sprintf("failed to resolve media url: %v", err), http.StatusBadGateway)
		return
	}

	http.Redirect(w, r, targetURL, http.StatusFound)
}

func (s *Server) resolveBaseURL(r *http.Request) string {
	if s.cfg.BaseURL != "" {
		return strings.TrimRight(s.cfg.BaseURL, "/")
	}
	if r.Host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	}
	return scheme + "://" + r.Host
}

func writeRSS(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) getCache(key string) ([]byte, bool) {
	s.cacheMu.RLock()
	entry, ok := s.cache[key]
	s.cacheMu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	return entry.xml, true
}

func (s *Server) setCache(key string, data []byte) {
	s.cacheMu.Lock()
	s.cache[key] = cacheEntry{
		xml:       data,
		expiresAt: time.Now().Add(s.cfg.CacheTTL),
	}
	s.cacheMu.Unlock()
}
