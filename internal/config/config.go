package config

import (
	"os"
	"strconv"
)

type Config struct {
	Port                      string
	DatabaseURL               string
	RedisURL                  string
	NodeID                    int64
	DefaultTTLSeconds         int64
	MaxTTLSeconds             int64
	RateLimitIPLimit          int
	RateLimitIPBurst          int
	RateLimitAPIKeyLimit      int
	RateLimitAPIKeyBurst      int
	DuplicateDetectionEnabled bool
}

func Load() *Config {
	return &Config{
		Port:                      getEnv("PORT", ":8080"),
		DatabaseURL:               getEnv("DATABASE_URL", "postgres://postgres:password@localhost:5432/url_shortener?sslmode=disable"),
		RedisURL:                  getEnv("REDIS_URL", "redis://localhost:6379/0"),
		NodeID:                    getEnvAsInt64("NODE_ID", 1),
		DefaultTTLSeconds:         getEnvAsInt64("DEFAULT_TTL_SECONDS", 86400), // 1 day
		MaxTTLSeconds:             getEnvAsInt64("MAX_TTL_SECONDS", 31536000),  // 1 year
		RateLimitIPLimit:          getEnvAsInt("RATE_LIMIT_IP_LIMIT", 10),      // 10 req/min
		RateLimitIPBurst:          getEnvAsInt("RATE_LIMIT_IP_BURST", 20),
		RateLimitAPIKeyLimit:      getEnvAsInt("RATE_LIMIT_API_KEY_LIMIT", 100), // 100 req/min
		RateLimitAPIKeyBurst:      getEnvAsInt("RATE_LIMIT_API_KEY_BURST", 150),
		DuplicateDetectionEnabled: getEnvAsBool("DUPLICATE_DETECTION_ENABLED", true),
	}
}

func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func getEnvAsInt(key string, fallback int) int {
	valStr := getEnv(key, "")
	if val, err := strconv.Atoi(valStr); err == nil {
		return val
	}
	return fallback
}

func getEnvAsInt64(key string, fallback int64) int64 {
	valStr := getEnv(key, "")
	if val, err := strconv.ParseInt(valStr, 10, 64); err == nil {
		return val
	}
	return fallback
}

func getEnvAsBool(key string, fallback bool) bool {
	valStr := getEnv(key, "")
	if val, err := strconv.ParseBool(valStr); err == nil {
		return val
	}
	return fallback
}
