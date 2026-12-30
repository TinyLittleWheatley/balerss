package server

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	balecommon "github.com/TinyLittleWheatley/balerss/gen/bale/common"
	"github.com/TinyLittleWheatley/balerss/internal/bale"
)

type fakeFetcher struct {
	chat    *bale.ChatHistory
	chatErr error
	fileURL string
	fileErr error
	calls   int
}

func (f *fakeFetcher) LoadChat(_ context.Context, _ int32, _ string, _ int32) (*bale.ChatHistory, error) {
	f.calls++
	return f.chat, f.chatErr
}

func (f *fakeFetcher) GetFileURL(_ context.Context, _, _ int64, _ int32) (string, error) {
	return f.fileURL, f.fileErr
}

func TestServerEndpoints(t *testing.T) {
	fetcher := &fakeFetcher{
		chat: &bale.ChatHistory{
			Peer: bale.PeerInfo{ID: 1423188532, Type: bale.PeerTypePrivate, Title: "Test Chat"},
			Users: map[int32]bale.UserSummary{
				1423188532: {ID: 1423188532, Name: "Test User"},
			},
			Messages: []*balecommon.Pin{
				{
					SenderUid: 1423188532,
					Rid:       42,
					Date:      1772967398242,
					Message: &balecommon.OriginalMessage{
						TextMessage: &balecommon.TextMessage{Text: "Hello RSS"},
					},
				},
			},
		},
		fileURL: "https://files.bale.ai/signed/example.jpg",
	}

	srv := New(fetcher, Config{CacheTTL: time.Minute})

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET / status = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?uid=1423188532", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?uid=1423188532 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/rss+xml") {
		t.Fatalf("Content-Type = %q, want application/rss+xml", ct)
	}
	var doc any
	if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("response is not valid XML: %v", err)
	}
	if !strings.Contains(rec.Body.String(), "Hello RSS") {
		t.Fatalf("response missing message text: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?uid=1423188532", nil))
	if rec.Code != http.StatusOK || fetcher.calls != 1 {
		t.Fatalf("expected cache hit: status=%d calls=%d", rec.Code, fetcher.calls)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rss/1423188532", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rss/1423188532 status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media?file_id=12&access_hash=34", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != fetcher.fileURL {
		t.Fatalf("GET /media status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", rec.Code)
	}

	fetcher.chatErr = bale.ErrPeerNotFound
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?uid=999999&nocache=1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("not found status = %d, want 404", rec.Code)
	}
}
