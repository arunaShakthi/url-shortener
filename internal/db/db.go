package db

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"url-shortener/internal/handler"
	"url-shortener/internal/worker"
)

//go:embed schema.sql
var initSchema string

type DB struct {
	Pool *pgxpool.Pool
}

func Connect(ctx context.Context, connStr string) (*DB, error) {
	config, err := pgxpool.ParseConfig(connStr)
	if err != nil {
		return nil, fmt.Errorf("unable to parse db config: %w", err)
	}

	config.MaxConns = 25
	config.MinConns = 5
	config.MaxConnLifetime = 30 * time.Minute
	config.MaxConnIdleTime = 15 * time.Minute

	var pool *pgxpool.Pool
	for i := 0; i < 5; i++ {
		pool, err = pgxpool.NewWithConfig(ctx, config)
		if err == nil {
			err = pool.Ping(ctx)
			if err == nil {
				break
			}
		}
		slog.Warn("Failed to connect to database, retrying in 2 seconds...", "attempt", i+1, "error", err)
		time.Sleep(2 * time.Second)
	}

	if err != nil {
		return nil, fmt.Errorf("unable to connect to database: %w", err)
	}

	slog.Info("Connected to PostgreSQL successfully")

	db := &DB{Pool: pool}
	if err := db.RunMigrations(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	return db, nil
}

func (db *DB) RunMigrations(ctx context.Context) error {
	slog.Info("Running database migrations...")
	_, err := db.Pool.Exec(ctx, initSchema)
	if err != nil {
		return fmt.Errorf("migration execution failed: %w", err)
	}
	slog.Info("Database migrations completed successfully")
	return nil
}

func (db *DB) Close() {
	if db.Pool != nil {
		db.Pool.Close()
	}
}

func (db *DB) WriteClicks(ctx context.Context, clicks []worker.Click) error {
	rows := make([][]interface{}, len(clicks))
	for i, c := range clicks {
		rows[i] = []interface{}{c.ShortCode, c.ClickedAt, c.Referrer, c.UserAgent, c.IPHash}
	}

	_, err := db.Pool.CopyFrom(
		ctx,
		pgx.Identifier{"clicks"},
		[]string{"short_code", "clicked_at", "referrer", "user_agent", "ip_hash"},
		pgx.CopyFromRows(rows),
	)
	return err
}

func (db *DB) CheckDuplicate(ctx context.Context, longURL string) (string, *time.Time, error) {
	var shortCode string
	var expiresAt *time.Time
	err := db.Pool.QueryRow(ctx,
		`SELECT short_code, expires_at FROM links 
		 WHERE long_url = $1 AND custom_alias = FALSE AND (expires_at IS NULL OR expires_at > NOW())
		 LIMIT 1`, longURL).Scan(&shortCode, &expiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil, handler.ErrLinkNotFound
		}
		return "", nil, err
	}
	return shortCode, expiresAt, nil
}

func (db *DB) CheckExists(ctx context.Context, shortCode string) (bool, error) {
	var exists bool
	err := db.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM links WHERE short_code = $1)", shortCode).Scan(&exists)
	return exists, err
}

func (db *DB) InsertLink(ctx context.Context, shortCode, longURL string, customAlias bool, expiresAt *time.Time, apiKeyID *int64) error {
	_, err := db.Pool.Exec(ctx,
		`INSERT INTO links (short_code, long_url, custom_alias, expires_at, api_key_id) 
		 VALUES ($1, $2, $3, $4, $5)`,
		shortCode, longURL, customAlias, expiresAt, apiKeyID)
	return err
}

func (db *DB) GetLink(ctx context.Context, shortCode string) (string, *time.Time, error) {
	var longURL string
	var expiresAt *time.Time
	err := db.Pool.QueryRow(ctx, "SELECT long_url, expires_at FROM links WHERE short_code = $1", shortCode).Scan(&longURL, &expiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil, handler.ErrLinkNotFound
		}
		return "", nil, err
	}
	return longURL, expiresAt, nil
}

func (db *DB) DeleteLink(ctx context.Context, shortCode string) (int64, error) {
	cmdTag, err := db.Pool.Exec(ctx, "DELETE FROM links WHERE short_code = $1", shortCode)
	if err != nil {
		return 0, err
	}
	return cmdTag.RowsAffected(), nil
}

func (db *DB) GetStats(ctx context.Context, shortCode string) (int64, []handler.ReferrerStat, []handler.TimelineStat, error) {
	var clickCount int64
	err := db.Pool.QueryRow(ctx, "SELECT COUNT(*) FROM clicks WHERE short_code = $1", shortCode).Scan(&clickCount)
	if err != nil {
		return 0, nil, nil, err
	}

	rows, err := db.Pool.Query(ctx,
		`SELECT COALESCE(referrer, 'direct') as ref, COUNT(*) as cnt 
		 FROM clicks 
		 WHERE short_code = $1 
		 GROUP BY ref 
		 ORDER BY cnt DESC 
		 LIMIT 5`, shortCode)
	if err != nil {
		return 0, nil, nil, err
	}
	defer rows.Close()

	var referrers []handler.ReferrerStat
	for rows.Next() {
		var ref string
		var count int64
		if err := rows.Scan(&ref, &count); err != nil {
			return 0, nil, nil, err
		}
		referrers = append(referrers, handler.ReferrerStat{Referrer: ref, Count: count})
	}

	timeRows, err := db.Pool.Query(ctx,
		`SELECT date_trunc('hour', clicked_at) as hr, COUNT(*) as cnt 
		 FROM clicks 
		 WHERE short_code = $1 AND clicked_at > NOW() - INTERVAL '24 hours' 
		 GROUP BY hr 
		 ORDER BY hr ASC`, shortCode)
	if err != nil {
		return 0, nil, nil, err
	}
	defer timeRows.Close()

	var timeline []handler.TimelineStat
	for timeRows.Next() {
		var hr time.Time
		var count int64
		if err := timeRows.Scan(&hr, &count); err != nil {
			return 0, nil, nil, err
		}
		timeline = append(timeline, handler.TimelineStat{Hour: hr, Count: count})
	}

	return clickCount, referrers, timeline, nil
}

func (db *DB) GetAPIKey(ctx context.Context, keyHash string) (int64, int, int, error) {
	var id int64
	var rateLimit int
	var rateBurst int
	err := db.Pool.QueryRow(ctx,
		"SELECT id, rate_limit, rate_burst FROM api_keys WHERE key_hash = $1", keyHash).
		Scan(&id, &rateLimit, &rateBurst)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, 0, handler.ErrKeyNotFound
		}
		return 0, 0, 0, err
	}
	return id, rateLimit, rateBurst, nil
}

func (db *DB) Ping(ctx context.Context) error {
	return db.Pool.Ping(ctx)
}
