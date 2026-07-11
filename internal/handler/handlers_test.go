package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"url-shortener/internal/cache"
	"url-shortener/internal/config"
	"url-shortener/internal/idgen"
	"url-shortener/internal/worker"
)

type mockLink struct {
	longURL     string
	customAlias bool
	expiresAt   *time.Time
	apiKeyID    *int64
}

type MockStorer struct {
	links   map[string]mockLink
	apiKeys map[string]struct {
		id    int64
		limit int
		burst int
	}
}

func NewMockStorer() *MockStorer {
	return &MockStorer{
		links:   make(map[string]mockLink),
		apiKeys: make(map[string]struct{ id int64; limit int; burst int }),
	}
}

func (m *MockStorer) GetLink(ctx context.Context, shortCode string) (string, *time.Time, error) {
	link, ok := m.links[shortCode]
	if !ok {
		return "", nil, ErrLinkNotFound
	}
	return link.longURL, link.expiresAt, nil
}

func (m *MockStorer) InsertLink(ctx context.Context, shortCode, longURL string, customAlias bool, expiresAt *time.Time, apiKeyID *int64) error {
	if _, ok := m.links[shortCode]; ok {
		return errors.New("unique_violation (23505)")
	}
	m.links[shortCode] = mockLink{
		longURL:     longURL,
		customAlias: customAlias,
		expiresAt:   expiresAt,
		apiKeyID:    apiKeyID,
	}
	return nil
}

func (m *MockStorer) DeleteLink(ctx context.Context, shortCode string) (int64, error) {
	if _, ok := m.links[shortCode]; !ok {
		return 0, nil
	}
	delete(m.links, shortCode)
	return 1, nil
}

func (m *MockStorer) GetStats(ctx context.Context, shortCode string) (int64, []ReferrerStat, []TimelineStat, error) {
	return 42, []ReferrerStat{{Referrer: "google.com", Count: 30}}, []TimelineStat{{Hour: time.Now(), Count: 42}}, nil
}

func (m *MockStorer) GetAPIKey(ctx context.Context, keyHash string) (int64, int, int, error) {
	key, ok := m.apiKeys[keyHash]
	if !ok {
		return 0, 0, 0, ErrKeyNotFound
	}
	return key.id, key.limit, key.burst, nil
}

func (m *MockStorer) CheckExists(ctx context.Context, shortCode string) (bool, error) {
	_, ok := m.links[shortCode]
	return ok, nil
}

func (m *MockStorer) CheckDuplicate(ctx context.Context, longURL string) (string, *time.Time, error) {
	for code, link := range m.links {
		if link.longURL == longURL && !link.customAlias {
			if link.expiresAt == nil || link.expiresAt.After(time.Now()) {
				return code, link.expiresAt, nil
			}
		}
	}
	return "", nil, ErrLinkNotFound
}

func (m *MockStorer) Ping(ctx context.Context) error {
	return nil
}

type MockClickWriter struct {
	clicks []worker.Click
}

func (m *MockClickWriter) WriteClicks(ctx context.Context, clicks []worker.Click) error {
	m.clicks = append(m.clicks, clicks...)
	return nil
}

func TestShortenEndpoint(t *testing.T) {
	cfg := config.Load()
	cfg.DuplicateDetectionEnabled = true

	storer := NewMockStorer()
	memCache := cache.NewMemoryCache()
	idGen, _ := idgen.NewGenerator(1)
	writer := &MockClickWriter{}
	pool := worker.NewAnalyticsPool(writer, 10, 5, time.Second)
	pool.Start()
	defer pool.Stop()

	h := NewHandler(cfg, storer, memCache, idGen, pool)

	t.Run("Create Short URL Success", func(t *testing.T) {
		reqBody, _ := json.Marshal(ShortenRequest{
			LongURL: "https://www.google.com",
		})
		req := httptest.NewRequest("POST", "/api/v1/shorten", bytes.NewBuffer(reqBody))
		rec := httptest.NewRecorder()

		h.Shorten(rec, req)

		assert.Equal(t, http.StatusCreated, rec.Code)

		var resp ShortenResponse
		err := json.NewDecoder(rec.Body).Decode(&resp)
		require.NoError(t, err)
		assert.NotEmpty(t, resp.ShortCode)
		assert.Contains(t, resp.ShortURL, resp.ShortCode)
		assert.NotNil(t, resp.ExpiresAt)

		// Assert it's stored
		exists, _ := storer.CheckExists(context.Background(), resp.ShortCode)
		assert.True(t, exists)
	})

	t.Run("Create Short URL Missing URL", func(t *testing.T) {
		reqBody, _ := json.Marshal(ShortenRequest{
			LongURL: "",
		})
		req := httptest.NewRequest("POST", "/api/v1/shorten", bytes.NewBuffer(reqBody))
		rec := httptest.NewRecorder()

		h.Shorten(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "long_url is required")
	})

	t.Run("Create Short URL Duplicate Custom Alias", func(t *testing.T) {
		// Insert first
		_ = storer.InsertLink(context.Background(), "myalias", "https://yahoo.com", true, nil, nil)

		reqBody, _ := json.Marshal(ShortenRequest{
			LongURL:     "https://bing.com",
			CustomAlias: "myalias",
		})
		req := httptest.NewRequest("POST", "/api/v1/shorten", bytes.NewBuffer(reqBody))
		rec := httptest.NewRecorder()

		h.Shorten(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Contains(t, rec.Body.String(), "Custom alias is already taken")
	})
}

func TestRedirectEndpoint(t *testing.T) {
	cfg := config.Load()
	storer := NewMockStorer()
	memCache := cache.NewMemoryCache()
	idGen, _ := idgen.NewGenerator(1)
	writer := &MockClickWriter{}
	pool := worker.NewAnalyticsPool(writer, 10, 5, time.Second)
	pool.Start()
	defer pool.Stop()

	h := NewHandler(cfg, storer, memCache, idGen, pool)

	// Pre-populate link
	longURL := "https://wikipedia.org"
	shortCode := "wiki"
	_ = storer.InsertLink(context.Background(), shortCode, longURL, false, nil, nil)

	t.Run("Successful Redirect", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/"+shortCode, nil)
		// Go 1.22+ wildcard path value injection
		req.SetPathValue("code", shortCode)
		rec := httptest.NewRecorder()

		h.Redirect(rec, req)

		assert.Equal(t, http.StatusFound, rec.Code)
		assert.Equal(t, longURL, rec.Header().Get("Location"))
	})

	t.Run("Link Not Found", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/unknown", nil)
		req.SetPathValue("code", "unknown")
		rec := httptest.NewRecorder()

		h.Redirect(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("Link Expired", func(t *testing.T) {
		pastTime := time.Now().Add(-1 * time.Hour)
		_ = storer.InsertLink(context.Background(), "expired", "https://old.com", false, &pastTime, nil)

		req := httptest.NewRequest("GET", "/expired", nil)
		req.SetPathValue("code", "expired")
		rec := httptest.NewRecorder()

		h.Redirect(rec, req)

		assert.Equal(t, http.StatusGone, rec.Code)
	})
}
