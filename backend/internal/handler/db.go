package handler

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ncd/backend/internal/repository"
)

const dialRetryCooldown = 5 * time.Second

var (
	Repo         *repository.Queries
	DBPool       *pgxpool.Pool
	dbPoolMutex  sync.RWMutex
	dbDialMutex  sync.Mutex
	lastDialFail time.Time
)

// initAllModules ensures all module tables and initial states are ready before exposing the pool.
func initAllModules(pool *pgxpool.Pool) {
	if pool == nil {
		return
	}

	var wg sync.WaitGroup
	initializers := []func(*pgxpool.Pool){
		InitTokensDB,
		InitAchievementsDB,
		InitNewsDB,
		InitApplicationsDB,
		InitDocumentsDB,
		InitFinanceDB,
		InitLearningSessionsDB,
	}

	wg.Add(len(initializers))
	for _, initFn := range initializers {
		go func(fn func(*pgxpool.Pool)) {
			defer wg.Done()
			fn(pool)
		}(initFn)
	}
	wg.Wait()

	InitPerformanceIndexes(pool)
}

func SetDB(pool *pgxpool.Pool, r *repository.Queries) {
	initAllModules(pool)

	dbPoolMutex.Lock()
	oldPool := DBPool
	DBPool = pool
	Repo = r
	dbPoolMutex.Unlock()

	if oldPool != nil && oldPool != pool {
		oldPool.Close()
	}
}

// GetDBPool mengembalikan DBPool yang aktif. Jika nil (misal cold-start Vercel atau delay koneksi),
// fungsi ini akan mencoba menghubungkan kembali secara lazy dan aman thread.
func GetDBPool() *pgxpool.Pool {
	dbPoolMutex.RLock()
	activePool := DBPool
	dbPoolMutex.RUnlock()
	if activePool != nil {
		return activePool
	}

	dbDialMutex.Lock()
	defer dbDialMutex.Unlock()

	dbPoolMutex.RLock()
	activePool = DBPool
	dbPoolMutex.RUnlock()
	if activePool != nil {
		return activePool
	}

	if !lastDialFail.IsZero() && time.Since(lastDialFail) < dialRetryCooldown {
		return nil
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil
	}

	dbURL = strings.Replace(dbURL, "pooler.supabase.com:5432", "pooler.supabase.com:6543", 1)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		lastDialFail = time.Now()
		log.Printf("[NCD Database Lazy] Gagal parse database URL: %v\n", err)
		return nil
	}

	poolCfg.MaxConns = 4
	poolCfg.MinConns = 0
	poolCfg.MaxConnIdleTime = 15 * time.Second
	poolCfg.MaxConnLifetime = 5 * time.Minute
	poolCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		lastDialFail = time.Now()
		log.Printf("[NCD Database Lazy] Gagal inisialisasi pool PostgreSQL: %v\n", err)
		return nil
	}

	if err := pool.Ping(ctx); err != nil {
		lastDialFail = time.Now()
		log.Printf("[NCD Database Lazy] Ping PostgreSQL timeout/gagal: %v\n", err)
		pool.Close()
		return nil
	}

	lastDialFail = time.Time{}
	log.Printf("[NCD Database Lazy] Berhasil terhubung ke PostgreSQL via Lazy Connect\n")
	repo := repository.New(pool)
	SetDB(pool, repo)
	return pool
}

func InitPerformanceIndexes(pool *pgxpool.Pool) {
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	indexQueries := []string{
		"CREATE INDEX IF NOT EXISTS idx_portal_applications_status ON portal_applications(status);",
		"CREATE INDEX IF NOT EXISTS idx_portal_applications_created ON portal_applications(created_at DESC);",
		"CREATE INDEX IF NOT EXISTS idx_access_tokens_key ON access_tokens(key);",
		"CREATE INDEX IF NOT EXISTS idx_access_tokens_role ON access_tokens(role);",
		"CREATE INDEX IF NOT EXISTS idx_portal_posts_published ON portal_posts(published_at DESC);",
		"CREATE INDEX IF NOT EXISTS idx_portal_competitions_status ON portal_competitions(status);",
		"CREATE INDEX IF NOT EXISTS idx_portal_finance_status_date ON portal_finance_transactions(status, transaction_date DESC);",
	}

	for _, q := range indexQueries {
		if _, err := pool.Exec(ctx, q); err != nil {
			log.Printf("[NCD Database Index] Gagal membuat indeks (%s): %v\n", q, err)
		}
	}
}
