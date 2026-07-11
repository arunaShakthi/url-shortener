//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"url-shortener/internal/cache"
	"url-shortener/internal/config"
	"url-shortener/internal/db"
	"url-shortener/internal/handler"
	"url-shortener/internal/idgen"
	"url-shortener/internal/ratelimit"
	"url-shortener/internal/worker"
)

func TestIntegrationShortenFlow(t *testing.T) {
	ctx := context.Background()

	// 1. Load configuration (expects Docker containers to be running on localhost)
	cfg := config.Load()
	cfg.DatabaseURL = "postgres://postgres:password@localhost:5432/url_shortener?sslmode=disable"
	cfg.RedisURL = "redis://localhost:6379/0"
	cfg.DuplicateDetectionEnabled = true
	cfg.RateLimitIPLimit = 5
	cfg.RateLimitIPBurst = 5

	// 2. Connect to Database and Redis
	dbClient, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Skip("Postgres is not running on localhost:5432, skipping integration test:", err)
		return
	}
	defer dbClient.Close()

	redisCache, err := cache.Connect(ctx, cfg.RedisURL)
	if err != nil {
		t.Skip("Redis is not running on localhost:6379, skipping integration test:", err)
		return
	}
	defer redisCache.Close()

	// Clear DB tables to start clean
	_, err = dbClient.Pool.Exec(ctx, "TRUNCATE clicks, links, api_keys CASCADE")
	require.NoError(t, err)

	// Clean Redis
	err = redisCache.Client().FlushDB(ctx).Err()
	require.NoError(t, err)

	// 3. Initialize components
	idGen, err := idgen.NewGenerator(1)
	require.NoError(t, err)

	limiter, err := ratelimit.NewRedisRateLimiter(ctx, redisCache.Client())
	require.NoError(t, err)

	// Ingest clicks with short flush interval for integration tests
	analyticsPool := worker.NewAnalyticsPool(dbClient, 100, 5, 50*time.Millisecond)
	analyticsPool.Start()
	defer analyticsPool.Stop()

	h := handler.NewHandler(cfg, dbClient, redisCache, idGen, analyticsPool)
	router := handler.NewRouter(cfg, dbClient, limiter, h)

	// Start test HTTP server
	server := httptest.NewServer(router)
	defer server.Close()

	// 4. Create an API Key in DB
	apiKey := "integration_test_api_key_123"
	hasher := sha256.New()
	hasher.Write([]byte(apiKey))
	keyHash := hex.EncodeToString(hasher.Sum(nil))

	_, err = dbClient.Pool.Exec(ctx,
		"INSERT INTO api_keys (key_hash, rate_limit, rate_burst) VALUES ($1, $2, $3)",
		keyHash, 10, 10)
	require.NoError(t, err)

	client := server.Client()

	var shortCode string

	// 5. Test Shortening URL
	t.Run("POST /api/v1/shorten with API Key", func(t *testing.T) {
		reqPayload := map[string]interface{}{
			"long_url": "https://www.wikipedia.org",
		}
		jsonBytes, _ := json.Marshal(reqPayload)

		req, err := http.NewRequest("POST", server.URL+"/api/v1/shorten", bytes.NewBuffer(jsonBytes))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", apiKey)

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusCreated, resp.StatusCode)

		var respData map[string]interface{}
		err = json.NewDecoder(resp.Body).Decode(&respData)
		require.NoError(t, err)

		shortCode = respData["short_code"].(string)
		assert.NotEmpty(t, shortCode)
		assert.Contains(t, respData["short_url"].(string), shortCode)
	})

	// 6. Test Redirection and click captures
	t.Run("GET /:code Redirect", func(t *testing.T) {
		req, err := http.NewRequest("GET", server.URL+"/"+shortCode, nil)
		require.NoError(t, err)
		req.Header.Set("User-Agent", "IntegrationTestAgent")
		req.Header.Set("Referer", "http://test-referrer.com")

		// Prevent auto-redirecting so we can inspect headers
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
		defer func() {
			client.CheckRedirect = nil
		}()

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusFound, resp.StatusCode)
		assert.Equal(t, "https://www.wikipedia.org", resp.Header.Get("Location"))

		// Confirm it was cached in Redis
		cachedVal, err := redisCache.Get(ctx, "url:"+shortCode)
		require.NoError(t, err)
		assert.Equal(t, "https://www.wikipedia.org", cachedVal)
	})

	// 7. Verify Click Analytics
	t.Run("Verify Stats via GET /api/v1/stats/:code", func(t *testing.T) {
		// Wait slightly to let the click worker pool write to the database
		time.Sleep(150 * time.Millisecond)

		req, err := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/stats/%s", server.URL, shortCode), nil)
		require.NoError(t, err)

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var stats handler.StatsResponse
		err = json.NewDecoder(resp.Body).Decode(&stats)
		require.NoError(t, err)

		assert.Equal(t, shortCode, stats.ShortCode)
		assert.Equal(t, int64(1), stats.ClickCount)
		require.NotEmpty(t, stats.TopReferrers)
		assert.Equal(t, "http://test-referrer.com", stats.TopReferrers[0].Referrer)
		assert.Equal(t, int64(1), stats.TopReferrers[0].Count)
	})

	// 8. Test Rate Limiting
	t.Run("Verify IP Rate Limiting", func(t *testing.T) {
		// We set limit to 5 per minute.
		// Make 5 successful requests, 6th should yield 429
		for i := 0; i < 5; i++ {
			req, _ := http.NewRequest("GET", server.URL+"/api/v1/health", nil)
			resp, err := client.Do(req)
			require.NoError(t, err)
			resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		}

		// 6th request
		req, _ := http.NewRequest("GET", server.URL+"/api/v1/health", nil)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
		assert.NotEmpty(t, resp.Header.Get("Retry-After"))
	})
}
