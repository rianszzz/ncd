package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ncd/backend/internal/middleware"
	"github.com/ncd/backend/internal/pagination"
	"github.com/ncd/backend/internal/storage"
)

type TransactionDTO struct {
	ID                string    `json:"id"`
	TransactionNumber string    `json:"transaction_number"`
	Type              string    `json:"type"` // "INCOME" or "EXPENSE"
	CategoryName      string    `json:"category_name"`
	Amount            float64   `json:"amount"`
	Description       string    `json:"description"`
	PersonInCharge    string    `json:"person_in_charge"`
	ReceiptURL        string    `json:"receipt_url"`
	Status            string    `json:"status"` // "DRAFT_PENDING", "VERIFIED", "PENDING_VOID", "VOID"
	TransactionDate   string    `json:"transaction_date"`
	MakerName         string    `json:"maker_name"`
	MakerID           string    `json:"maker_id"`
	VerifierName      string    `json:"verifier_name,omitempty"`
	VerifierID        string    `json:"verifier_id,omitempty"`
	VerifiedAt        string    `json:"verified_at,omitempty"`
	VoidReason        string    `json:"void_reason,omitempty"`
	VoidByName        string    `json:"void_by_name,omitempty"`
	VoidRequesterName string    `json:"void_requester_name,omitempty"`
	VoidRequesterID   string    `json:"void_requester_id,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}

type CreateTransactionRequest struct {
	Type            string  `json:"type"`
	CategoryName    string  `json:"category_name"`
	Amount          float64 `json:"amount"`
	Description     string  `json:"description"`
	PersonInCharge  string  `json:"person_in_charge"`
	ReceiptURL      string  `json:"receipt_url"`
	TransactionDate string  `json:"transaction_date"`
}

type VoidRequest struct {
	Reason string `json:"reason"`
}

const (
	transactionsDataFile  = "transactions.json"
	maxReceiptDataURISize = 4 * 1024 * 1024 // 4MB cap for base64 raster receipt
	maxFinanceAmount      = 999999999999.99 // Fits NUMERIC(14, 2)
	financeSelectColumns  = `id, transaction_number, type, category_name, amount, description, person_in_charge, receipt_url, status, transaction_date, maker_name, maker_id, verifier_name, verifier_id, verified_at, void_reason, void_by_name, void_requester_name, void_requester_id, created_at`
)

var allowedReceiptDataURIPrefixes = []string{
	"data:image/jpeg;base64,",
	"data:image/jpg;base64,",
	"data:image/png;base64,",
	"data:image/webp;base64,",
	"data:image/gif;base64,",
}

var (
	txLock        sync.RWMutex
	transactions  = []TransactionDTO{}
	financePoolMu sync.RWMutex
	financeDBPool *pgxpool.Pool
)

type scannable interface {
	Scan(dest ...any) error
}

func writeFinanceJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeFinanceError(w http.ResponseWriter, status int, message string) {
	writeFinanceJSON(w, status, map[string]string{"error": message})
}

func roundCurrency(val float64) float64 {
	return math.Round(val*100) / 100
}

// getFinancePool mengembalikan pool PostgreSQL untuk modul finance secara aman thread.
// Jika financeDBPool nil (misal cold-start), fungsi ini akan mencoba mengambil pool dari GetDBPool().
func getFinancePool() *pgxpool.Pool {
	financePoolMu.RLock()
	pool := financeDBPool
	financePoolMu.RUnlock()
	if pool != nil {
		return pool
	}

	pool = GetDBPool()
	if pool != nil {
		financePoolMu.Lock()
		if financeDBPool == nil {
			financeDBPool = pool
		}
		pool = financeDBPool
		financePoolMu.Unlock()
	}
	return pool
}

func scanTransaction(row scannable) (TransactionDTO, error) {
	var t TransactionDTO
	err := row.Scan(
		&t.ID,
		&t.TransactionNumber,
		&t.Type,
		&t.CategoryName,
		&t.Amount,
		&t.Description,
		&t.PersonInCharge,
		&t.ReceiptURL,
		&t.Status,
		&t.TransactionDate,
		&t.MakerName,
		&t.MakerID,
		&t.VerifierName,
		&t.VerifierID,
		&t.VerifiedAt,
		&t.VoidReason,
		&t.VoidByName,
		&t.VoidRequesterName,
		&t.VoidRequesterID,
		&t.CreatedAt,
	)
	return t, err
}

// InitFinanceDB sets up PostgreSQL persistence for finance transactions and syncs initial state.
func InitFinanceDB(pool *pgxpool.Pool) {
	if pool == nil {
		return
	}

	financePoolMu.Lock()
	financeDBPool = pool
	financePoolMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	createTableQuery := `
	CREATE TABLE IF NOT EXISTS portal_finance_transactions (
		id VARCHAR(100) PRIMARY KEY,
		transaction_number VARCHAR(100) NOT NULL UNIQUE,
		type VARCHAR(50) NOT NULL,
		category_name VARCHAR(150) NOT NULL,
		amount NUMERIC(14, 2) NOT NULL,
		description TEXT NOT NULL,
		person_in_charge VARCHAR(150) NOT NULL,
		receipt_url TEXT NOT NULL,
		status VARCHAR(50) NOT NULL DEFAULT 'DRAFT_PENDING',
		transaction_date VARCHAR(50) NOT NULL,
		maker_name VARCHAR(150) NOT NULL,
		maker_id VARCHAR(100) NOT NULL,
		verifier_name VARCHAR(150) DEFAULT '',
		verifier_id VARCHAR(100) DEFAULT '',
		verified_at VARCHAR(100) DEFAULT '',
		void_reason TEXT DEFAULT '',
		void_by_name VARCHAR(150) DEFAULT '',
		void_requester_name VARCHAR(150) DEFAULT '',
		void_requester_id VARCHAR(100) DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	ALTER TABLE portal_finance_transactions ADD COLUMN IF NOT EXISTS void_requester_name VARCHAR(150) DEFAULT '';
	ALTER TABLE portal_finance_transactions ADD COLUMN IF NOT EXISTS void_requester_id VARCHAR(100) DEFAULT '';
	CREATE INDEX IF NOT EXISTS idx_portal_finance_status_date ON portal_finance_transactions(status, transaction_date DESC);
	`
	if _, err := pool.Exec(ctx, createTableQuery); err != nil {
		log.Printf("[Finance DB] Gagal inisialisasi tabel/indeks: %v\n", err)
		return
	}

	// Dual-Sync Auto-Seed: Amankan seluruh transaksi lokal yang ada di transactions.json ke PostgreSQL
	txLock.RLock()
	txToSeed := make([]TransactionDTO, len(transactions))
	copy(txToSeed, transactions)
	txLock.RUnlock()

	for _, t := range txToSeed {
		if t.ID == "" {
			continue
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO portal_finance_transactions (
				id, transaction_number, type, category_name, amount, description, person_in_charge, receipt_url, status, transaction_date, maker_name, maker_id, verifier_name, verifier_id, verified_at, void_reason, void_by_name, void_requester_name, void_requester_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
			ON CONFLICT DO NOTHING
		`, t.ID, t.TransactionNumber, t.Type, t.CategoryName, t.Amount, t.Description, t.PersonInCharge, t.ReceiptURL, t.Status, t.TransactionDate, t.MakerName, t.MakerID, t.VerifierName, t.VerifierID, t.VerifiedAt, t.VoidReason, t.VoidByName, t.VoidRequesterName, t.VoidRequesterID, t.CreatedAt); err != nil {
			log.Printf("[Finance DB] Gagal seed transaksi lokal %s: %v\n", t.ID, err)
		}
	}

	SyncFinanceFromDB(ctx, pool)
}

// SyncFinanceFromDB loads transactions from PostgreSQL into memory and updates disk cache.
func SyncFinanceFromDB(ctx context.Context, pool *pgxpool.Pool) {
	if pool == nil {
		return
	}

	rows, err := pool.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM portal_finance_transactions
		ORDER BY transaction_date DESC, created_at DESC
	`, financeSelectColumns))
	if err != nil {
		log.Printf("[Finance Sync] Query error: %v\n", err)
		return
	}
	defer rows.Close()

	loaded := []TransactionDTO{}
	for rows.Next() {
		t, scanErr := scanTransaction(rows)
		if scanErr != nil {
			log.Printf("[Finance Sync] Scan row error: %v\n", scanErr)
			return
		}
		loaded = append(loaded, t)
	}
	if err := rows.Err(); err != nil {
		log.Printf("[Finance Sync] Rows iteration error: %v\n", err)
		return
	}

	txLock.Lock()
	// Keamanan Data: Hanya perbarui memori & disk jika seluruh row berhasil dimuat utuh dari database
	if len(loaded) > 0 || len(transactions) == 0 {
		transactions = loaded
		saveTransactionsToDiskLocked()
	}
	txLock.Unlock()
}

func saveTransactionsToDiskLocked() {
	_ = storage.SaveJSON(transactionsDataFile, transactions)
}

func loadTransactionsFromDisk() {
	txLock.Lock()
	defer txLock.Unlock()

	var loaded []TransactionDTO
	if err := storage.LoadJSON(transactionsDataFile, &loaded); err == nil {
		transactions = loaded
		return
	}
	saveTransactionsToDiskLocked()
}

func init() {
	loadTransactionsFromDisk()
}

func upsertLocalTransaction(tx TransactionDTO) {
	txLock.Lock()
	defer txLock.Unlock()

	for i := range transactions {
		if transactions[i].ID == tx.ID {
			transactions[i] = tx
			saveTransactionsToDiskLocked()
			return
		}
	}
	transactions = append([]TransactionDTO{tx}, transactions...)
	saveTransactionsToDiskLocked()
}

func removeLocalTransaction(id string) {
	txLock.Lock()
	defer txLock.Unlock()

	for i := range transactions {
		if transactions[i].ID == id {
			transactions = append(transactions[:i], transactions[i+1:]...)
			saveTransactionsToDiskLocked()
			return
		}
	}
}

func getTransactionByIDFromDB(ctx context.Context, pool *pgxpool.Pool, id string) (TransactionDTO, error) {
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	row := pool.QueryRow(qCtx, fmt.Sprintf(`
		SELECT %s
		FROM portal_finance_transactions
		WHERE id = $1
	`, financeSelectColumns), id)
	return scanTransaction(row)
}

func GetCashSummary(w http.ResponseWriter, r *http.Request) {
	var totalIncome, totalExpense float64
	var pendingCount int

	pool := getFinancePool()
	if pool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		err := pool.QueryRow(ctx, `
			SELECT
				COALESCE(SUM(CASE WHEN status IN ('VERIFIED', 'PENDING_VOID') AND type = 'INCOME' THEN amount ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN status IN ('VERIFIED', 'PENDING_VOID') AND type = 'EXPENSE' THEN amount ELSE 0 END), 0),
				COALESCE(COUNT(*) FILTER (WHERE status IN ('DRAFT_PENDING', 'PENDING_VOID')), 0)
			FROM portal_finance_transactions
		`).Scan(&totalIncome, &totalExpense, &pendingCount)
		if err != nil {
			log.Printf("[Finance Summary] Database query error: %v\n", err)
			writeFinanceError(w, http.StatusInternalServerError, "Gagal memuat ringkasan kas dari database")
			return
		}
	} else {
		txLock.RLock()
		for _, tx := range transactions {
			if tx.Status == "VERIFIED" || tx.Status == "PENDING_VOID" {
				switch tx.Type {
				case "INCOME":
					totalIncome += tx.Amount
				case "EXPENSE":
					totalExpense += tx.Amount
				}
			}
			if tx.Status == "DRAFT_PENDING" || tx.Status == "PENDING_VOID" {
				pendingCount++
			}
		}
		txLock.RUnlock()
	}

	totalIncome = roundCurrency(totalIncome)
	totalExpense = roundCurrency(totalExpense)
	balance := roundCurrency(totalIncome - totalExpense)

	summary := map[string]any{
		"current_balance": balance,
		"total_income":    totalIncome,
		"total_expense":   totalExpense,
		"pending_drafts":  pendingCount,
		"last_updated":    time.Now().Format("02 Jan 2006, 15:04 WIB"),
	}

	writeFinanceJSON(w, http.StatusOK, summary)
}

func ListTransactions(w http.ResponseWriter, r *http.Request) {
	page, limit := pagination.Parse(r, 20, 100)

	pool := getFinancePool()
	if pool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		var total int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM portal_finance_transactions`).Scan(&total); err != nil {
			log.Printf("[Finance List] Count query error: %v\n", err)
			writeFinanceError(w, http.StatusInternalServerError, "Gagal memuat daftar transaksi dari database")
			return
		}

		paged := []TransactionDTO{}
		offset := (page - 1) * limit
		if total > 0 && offset < total {
			rows, err := pool.Query(ctx, fmt.Sprintf(`
				SELECT %s
				FROM portal_finance_transactions
				ORDER BY transaction_date DESC, created_at DESC
				LIMIT $1 OFFSET $2
			`, financeSelectColumns), limit, offset)
			if err != nil {
				log.Printf("[Finance List] Query error: %v\n", err)
				writeFinanceError(w, http.StatusInternalServerError, "Gagal memuat daftar transaksi dari database")
				return
			}
			defer rows.Close()

			for rows.Next() {
				t, scanErr := scanTransaction(rows)
				if scanErr != nil {
					log.Printf("[Finance List] Scan row error: %v\n", scanErr)
					writeFinanceError(w, http.StatusInternalServerError, "Gagal memproses data transaksi")
					return
				}
				paged = append(paged, t)
			}
			if err := rows.Err(); err != nil {
				log.Printf("[Finance List] Rows error: %v\n", err)
				writeFinanceError(w, http.StatusInternalServerError, "Gagal membaca data transaksi")
				return
			}
		}

		pagination.SetHeaders(w, total, page, limit)
		writeFinanceJSON(w, http.StatusOK, paged)
		return
	}

	txLock.RLock()
	paged, total := pagination.Slice(transactions, page, limit)
	result := make([]TransactionDTO, len(paged))
	copy(result, paged)
	txLock.RUnlock()

	pagination.SetHeaders(w, total, page, limit)
	writeFinanceJSON(w, http.StatusOK, result)
}

func getTransactionMonthPrefix(txDateStr string) string {
	parsedDate, err := time.Parse("2006-01-02", txDateStr)
	prefixMonth := time.Now().Format("200601")
	if err == nil {
		prefixMonth = parsedDate.Format("200601")
	}
	return fmt.Sprintf("NCD-TRX-%s-", prefixMonth)
}

func maxSeqInMemoryLocked(prefix string) int {
	maxSeq := 0
	for _, tx := range transactions {
		if strings.HasPrefix(tx.TransactionNumber, prefix) {
			suffix := strings.TrimPrefix(tx.TransactionNumber, prefix)
			if seq, convErr := strconv.Atoi(suffix); convErr == nil && seq > maxSeq {
				maxSeq = seq
			}
		}
	}
	return maxSeq
}

func maxSeqInDB(ctx context.Context, pool *pgxpool.Pool, prefix string) int {
	if pool == nil {
		return 0
	}
	dbCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var dbMax int
	err := pool.QueryRow(dbCtx, `
		SELECT COALESCE(MAX(CAST(SUBSTRING(transaction_number FROM (LENGTH($2) + 1)) AS INT)), 0)
		FROM portal_finance_transactions
		WHERE transaction_number LIKE $1
		  AND SUBSTRING(transaction_number FROM (LENGTH($2) + 1)) ~ '^[0-9]{1,9}$'
	`, prefix+"%", prefix).Scan(&dbMax)
	if err != nil {
		log.Printf("[Finance Seq] Query MAX transaction number error: %v\n", err)
		return 0
	}
	return dbMax
}

func pickNextCandidate(prefix string, maxSeq int, skipNumbers map[string]bool) string {
	candidateSeq := maxSeq + 1
	for {
		candidate := fmt.Sprintf("%s%04d", prefix, candidateSeq)
		if skipNumbers == nil || !skipNumbers[candidate] {
			return candidate
		}
		candidateSeq++
	}
}

// generateNextTransactionNumberLocked calculates the next sequential transaction number for the given month prefix.
// Must be called with txLock held.
func generateNextTransactionNumberLocked(ctx context.Context, pool *pgxpool.Pool, txDateStr string, skipNumbers map[string]bool) string {
	prefix := getTransactionMonthPrefix(txDateStr)
	maxSeq := maxSeqInMemoryLocked(prefix)
	if dbMax := maxSeqInDB(ctx, pool, prefix); dbMax > maxSeq {
		maxSeq = dbMax
	}
	return pickNextCandidate(prefix, maxSeq, skipNumbers)
}

func generateNextTransactionNumber(ctx context.Context, pool *pgxpool.Pool, txDateStr string, skipNumbers map[string]bool) string {
	prefix := getTransactionMonthPrefix(txDateStr)

	txLock.RLock()
	maxSeq := maxSeqInMemoryLocked(prefix)
	txLock.RUnlock()

	if dbMax := maxSeqInDB(ctx, pool, prefix); dbMax > maxSeq {
		maxSeq = dbMax
	}
	return pickNextCandidate(prefix, maxSeq, skipNumbers)
}

func requireBendaharaClaims(w http.ResponseWriter, r *http.Request, actionError string) (*middleware.UserClaims, bool) {
	claims, _ := r.Context().Value(middleware.UserContextKey).(*middleware.UserClaims)
	if claims == nil || (claims.Role != "BENDAHARA_I" && claims.Role != "BENDAHARA_II") {
		writeFinanceError(w, http.StatusForbidden, actionError)
		return nil, false
	}
	return claims, true
}

func validateTransactionRequest(req *CreateTransactionRequest) (string, string) {
	if math.IsNaN(req.Amount) || math.IsInf(req.Amount, 0) || req.Amount <= 0 || req.Amount > maxFinanceAmount {
		return "", "Nominal transaksi harus lebih dari 0 dan berada dalam batas wajar"
	}
	req.Amount = roundCurrency(req.Amount)

	req.Description = strings.TrimSpace(req.Description)
	req.ReceiptURL = strings.TrimSpace(req.ReceiptURL)
	req.PersonInCharge = strings.TrimSpace(req.PersonInCharge)
	req.CategoryName = strings.TrimSpace(req.CategoryName)

	if req.Description == "" || req.ReceiptURL == "" {
		return "", "Nominal > 0, deskripsi, dan link foto nota wajib diisi"
	}

	cleanType := strings.ToUpper(strings.TrimSpace(req.Type))
	if cleanType != "INCOME" && cleanType != "EXPENSE" {
		return "", "Jenis mutasi wajib berupa 'INCOME' (Pemasukan) atau 'EXPENSE' (Pengeluaran)"
	}
	req.Type = cleanType

	lowerReceipt := strings.ToLower(req.ReceiptURL)
	isHTTPURL := strings.HasPrefix(lowerReceipt, "http://") || strings.HasPrefix(lowerReceipt, "https://")
	isSafeDataURI := false
	for _, prefix := range allowedReceiptDataURIPrefixes {
		if strings.HasPrefix(lowerReceipt, prefix) {
			isSafeDataURI = true
			break
		}
	}

	if !isSafeDataURI && !isHTTPURL {
		return "", "Format bukti nota tidak valid (harus berupa tautan http/https atau gambar PNG/JPG/WEBP/GIF)"
	}

	if (isHTTPURL && len(req.ReceiptURL) > 2048) || (isSafeDataURI && len(req.ReceiptURL) > maxReceiptDataURISize) ||
		len(req.Description) > 1000 || len(req.PersonInCharge) > 200 || len(req.CategoryName) > 100 {
		return "", "Panjang isian data transaksi melebihi batas yang diizinkan"
	}

	txDate := strings.TrimSpace(req.TransactionDate)
	if txDate != "" {
		if _, err := time.Parse("2006-01-02", txDate); err != nil {
			return "", "Format tanggal transaksi tidak valid (wajib YYYY-MM-DD)"
		}
	}

	return txDate, ""
}

// mutateTransaction updates a transaction in PostgreSQL (when connected) with error/concurrency checks
// or in the in-memory store (when running offline/tests), keeping memory & disk synchronized on success.
func mutateTransaction(
	w http.ResponseWriter,
	r *http.Request,
	id string,
	action func(tx TransactionDTO) (updated TransactionDTO, sqlQuery string, sqlArgs []any, errStatus int, errMsg string),
) {
	if id == "" {
		writeFinanceError(w, http.StatusBadRequest, "ID transaksi wajib disertakan")
		return
	}

	pool := getFinancePool()
	if pool != nil {
		tx, err := getTransactionByIDFromDB(r.Context(), pool, id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeFinanceError(w, http.StatusNotFound, "Transaksi tidak ditemukan")
				return
			}
			log.Printf("[Finance Mutate] Database fetch error for %s: %v\n", id, err)
			writeFinanceError(w, http.StatusInternalServerError, "Gagal mengambil data transaksi dari database")
			return
		}

		updated, sqlQuery, sqlArgs, errStatus, errMsg := action(tx)
		if errStatus != 0 {
			writeFinanceError(w, errStatus, errMsg)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		cmdTag, err := pool.Exec(ctx, sqlQuery, sqlArgs...)
		if err != nil {
			log.Printf("[Finance Mutate] Database update error for %s: %v\n", id, err)
			writeFinanceError(w, http.StatusInternalServerError, "Gagal memperbarui transaksi di database")
			return
		}
		if cmdTag.RowsAffected() == 0 {
			writeFinanceError(w, http.StatusConflict, "Status transaksi telah berubah secara bersamaan. Silakan muat ulang dan coba lagi.")
			return
		}

		upsertLocalTransaction(updated)
		writeFinanceJSON(w, http.StatusOK, updated)
		return
	}

	txLock.Lock()
	defer txLock.Unlock()

	for i, tx := range transactions {
		if tx.ID == id {
			updated, _, _, errStatus, errMsg := action(tx)
			if errStatus != 0 {
				writeFinanceError(w, errStatus, errMsg)
				return
			}
			transactions[i] = updated
			saveTransactionsToDiskLocked()
			writeFinanceJSON(w, http.StatusOK, updated)
			return
		}
	}

	writeFinanceError(w, http.StatusNotFound, "Transaksi tidak ditemukan")
}

func CreateTransaction(w http.ResponseWriter, r *http.Request) {
	claims, ok := requireBendaharaClaims(w, r, "Akses ditolak: Pemisahan wewenang (Segregation of Duties). Hanya Bendahara I dan Bendahara II yang berwenang mencatat transaksi kas.")
	if !ok {
		return
	}

	var req CreateTransactionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFinanceError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	txDate, validationErr := validateTransactionRequest(&req)
	if validationErr != "" {
		writeFinanceError(w, http.StatusBadRequest, validationErr)
		return
	}
	if txDate == "" {
		txDate = time.Now().Format("2006-01-02")
	}

	makerName := fmt.Sprintf("%s (%s)", claims.FullName, claims.Role)
	makerID := claims.UserID
	skipMap := make(map[string]bool)

	pool := getFinancePool()
	if pool != nil {
		for attempt := 0; attempt < 5; attempt++ {
			txNum := generateNextTransactionNumber(r.Context(), pool, txDate, skipMap)
			newTx := TransactionDTO{
				ID:                uuid.New().String(),
				TransactionNumber: txNum,
				Type:              req.Type,
				CategoryName:      req.CategoryName,
				Amount:            req.Amount,
				Description:       req.Description,
				PersonInCharge:    req.PersonInCharge,
				ReceiptURL:        req.ReceiptURL,
				Status:            "DRAFT_PENDING",
				TransactionDate:   txDate,
				MakerName:         makerName,
				MakerID:           makerID,
				CreatedAt:         time.Now(),
			}

			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			_, dbErr := pool.Exec(ctx, `
				INSERT INTO portal_finance_transactions (
					id, transaction_number, type, category_name, amount, description, person_in_charge, receipt_url, status, transaction_date, maker_name, maker_id, created_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			`, newTx.ID, newTx.TransactionNumber, newTx.Type, newTx.CategoryName, newTx.Amount, newTx.Description, newTx.PersonInCharge, newTx.ReceiptURL, newTx.Status, newTx.TransactionDate, newTx.MakerName, newTx.MakerID, newTx.CreatedAt)
			cancel()

			if dbErr != nil {
				errStr := dbErr.Error()
				if strings.Contains(errStr, "23505") || strings.Contains(errStr, "duplicate key") || strings.Contains(errStr, "unique constraint") {
					log.Printf("[Finance Create] Duplicate transaction number detected: %s. Retrying next sequence...\n", txNum)
					skipMap[txNum] = true
					continue
				}

				log.Printf("[Finance Create] Database INSERT error: %v\n", dbErr)
				if os.Getenv("APP_ENV") == "production" {
					writeFinanceError(w, http.StatusInternalServerError, "Gagal memproses transaksi kas di basis data. Silakan coba kembali.")
				} else {
					writeFinanceError(w, http.StatusInternalServerError, fmt.Sprintf("Gagal menyimpan transaksi ke database: %v", dbErr))
				}
				return
			}

			upsertLocalTransaction(newTx)
			writeFinanceJSON(w, http.StatusCreated, newTx)
			return
		}

		writeFinanceError(w, http.StatusInternalServerError, "Gagal mengalokasikan nomor transaksi unik setelah beberapa percobaan")
		return
	}

	txLock.Lock()
	txNum := generateNextTransactionNumberLocked(r.Context(), nil, txDate, skipMap)
	newTx := TransactionDTO{
		ID:                uuid.New().String(),
		TransactionNumber: txNum,
		Type:              req.Type,
		CategoryName:      req.CategoryName,
		Amount:            req.Amount,
		Description:       req.Description,
		PersonInCharge:    req.PersonInCharge,
		ReceiptURL:        req.ReceiptURL,
		Status:            "DRAFT_PENDING",
		TransactionDate:   txDate,
		MakerName:         makerName,
		MakerID:           makerID,
		CreatedAt:         time.Now(),
	}
	transactions = append([]TransactionDTO{newTx}, transactions...)
	saveTransactionsToDiskLocked()
	txLock.Unlock()

	writeFinanceJSON(w, http.StatusCreated, newTx)
}

// UpdateTransaction memperbarui draft transaksi kas atau transaksi yang sebelumnya ditolak (VOID)
func UpdateTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	claims, ok := requireBendaharaClaims(w, r, "Akses ditolak: Pemisahan wewenang. Hanya Bendahara yang berwenang mengubah transaksi kas.")
	if !ok {
		return
	}

	var req CreateTransactionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFinanceError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	txDate, validationErr := validateTransactionRequest(&req)
	if validationErr != "" {
		writeFinanceError(w, http.StatusBadRequest, validationErr)
		return
	}

	mutateTransaction(w, r, id, func(tx TransactionDTO) (TransactionDTO, string, []any, int, string) {
		if tx.Status == "VERIFIED" || tx.Status == "PENDING_VOID" {
			return tx, "", nil, http.StatusBadRequest, "Transaksi berstatus VERIFIED atau PENDING_VOID terkunci dan tidak dapat diubah demi integritas audit"
		}

		isOwner := tx.MakerID != "" && tx.MakerID == claims.UserID
		isChecker := claims.Role == "BENDAHARA_II"
		if !isOwner && !isChecker {
			return tx, "", nil, http.StatusForbidden, "Forbidden: Anda tidak berhak mengubah draft transaksi milik pembuat lain"
		}

		tx.Type = req.Type
		tx.CategoryName = req.CategoryName
		tx.Amount = req.Amount
		tx.Description = req.Description
		tx.PersonInCharge = req.PersonInCharge
		tx.ReceiptURL = req.ReceiptURL
		if txDate != "" {
			tx.TransactionDate = txDate
		}

		// Audit Integrity & Maker-Checker:
		// Jika editor bukan pembuat awal (misal Checker mengedit nominal draft),
		// alihkan kepemilikan Maker ke editor agar editor tidak dapat mengesahkan (self-approve) revisinya sendiri.
		if !isOwner {
			tx.MakerID = claims.UserID
			tx.MakerName = fmt.Sprintf("%s (%s)", claims.FullName, claims.Role)
		}

		// Jika sebelumnya ditolak (VOID), ajukan ulang ke DRAFT_PENDING
		if tx.Status == "VOID" {
			tx.Status = "DRAFT_PENDING"
			reviser := fmt.Sprintf("%s (%s)", claims.FullName, claims.Role)
			tx.VoidReason = fmt.Sprintf("Direvisi & diajukan ulang oleh %s (Catatan penolakan sebelumnya: %s)", reviser, tx.VoidReason)
		}

		sqlQuery := `
			UPDATE portal_finance_transactions
			SET type = $1, category_name = $2, amount = $3, description = $4, person_in_charge = $5,
			    receipt_url = $6, transaction_date = $7, status = $8, void_reason = $9,
			    maker_id = $10, maker_name = $11
			WHERE id = $12 AND status IN ('DRAFT_PENDING', 'VOID')
		`
		sqlArgs := []any{
			tx.Type, tx.CategoryName, tx.Amount, tx.Description, tx.PersonInCharge,
			tx.ReceiptURL, tx.TransactionDate, tx.Status, tx.VoidReason,
			tx.MakerID, tx.MakerName, id,
		}
		return tx, sqlQuery, sqlArgs, 0, ""
	})
}

// DeleteTransaction menghapus draft transaksi kas atau transaksi yang dibatalkan
func DeleteTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeFinanceError(w, http.StatusBadRequest, "ID transaksi wajib disertakan")
		return
	}

	claims, ok := requireBendaharaClaims(w, r, "Akses ditolak: Pemisahan wewenang. Hanya Bendahara yang berwenang menghapus transaksi kas.")
	if !ok {
		return
	}

	canDelete := func(tx TransactionDTO) (int, string) {
		if tx.Status == "VERIFIED" || tx.Status == "PENDING_VOID" {
			return http.StatusBadRequest, "Transaksi sah (VERIFIED) atau sedang menunggu pembatalan (PENDING_VOID) tidak dapat dihapus"
		}
		isOwner := tx.MakerID != "" && tx.MakerID == claims.UserID
		isChecker := claims.Role == "BENDAHARA_II"
		if !isOwner && !isChecker {
			return http.StatusForbidden, "Forbidden: Anda tidak berhak menghapus draft transaksi milik pembuat lain"
		}
		return 0, ""
	}

	pool := getFinancePool()
	if pool != nil {
		tx, err := getTransactionByIDFromDB(r.Context(), pool, id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeFinanceError(w, http.StatusNotFound, "Transaksi tidak ditemukan")
				return
			}
			log.Printf("[Finance Delete] Database fetch error for %s: %v\n", id, err)
			writeFinanceError(w, http.StatusInternalServerError, "Gagal mengambil data transaksi dari database")
			return
		}

		if errStatus, errMsg := canDelete(tx); errStatus != 0 {
			writeFinanceError(w, errStatus, errMsg)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		cmdTag, err := pool.Exec(ctx, `
			DELETE FROM portal_finance_transactions
			WHERE id = $1 AND status IN ('DRAFT_PENDING', 'VOID')
		`, id)
		if err != nil {
			log.Printf("[Finance Delete] Database delete error for %s: %v\n", id, err)
			writeFinanceError(w, http.StatusInternalServerError, "Gagal menghapus transaksi dari database")
			return
		}
		if cmdTag.RowsAffected() == 0 {
			writeFinanceError(w, http.StatusConflict, "Status transaksi telah berubah secara bersamaan. Silakan muat ulang dan coba lagi.")
			return
		}

		removeLocalTransaction(id)
		writeFinanceJSON(w, http.StatusOK, map[string]string{
			"status":  "success",
			"message": "Draft transaksi berhasil dihapus",
		})
		return
	}

	txLock.Lock()
	defer txLock.Unlock()

	for i, tx := range transactions {
		if tx.ID == id {
			if errStatus, errMsg := canDelete(tx); errStatus != 0 {
				writeFinanceError(w, errStatus, errMsg)
				return
			}
			transactions = append(transactions[:i], transactions[i+1:]...)
			saveTransactionsToDiskLocked()
			writeFinanceJSON(w, http.StatusOK, map[string]string{
				"status":  "success",
				"message": "Draft transaksi berhasil dihapus",
			})
			return
		}
	}

	writeFinanceError(w, http.StatusNotFound, "Transaksi tidak ditemukan")
}

func VerifyTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	claims, _ := r.Context().Value(middleware.UserContextKey).(*middleware.UserClaims)

	if claims == nil || claims.Role != "BENDAHARA_II" {
		writeFinanceError(w, http.StatusForbidden, "Akses ditolak: Hanya Bendahara II (Checker) yang memiliki wewenang untuk mengesahkan transaksi kas")
		return
	}

	mutateTransaction(w, r, id, func(tx TransactionDTO) (TransactionDTO, string, []any, int, string) {
		if tx.Status != "DRAFT_PENDING" {
			return tx, "", nil, http.StatusBadRequest, "Hanya transaksi berstatus DRAFT_PENDING yang dapat diverifikasi / disetujui"
		}

		// Invariant Maker-Checker: Pembuat dilarang memverifikasi transaksinya sendiri
		if tx.MakerID != "" && tx.MakerID == claims.UserID {
			return tx, "", nil, http.StatusForbidden, "Maker-checker violation: Pembuat dilarang memverifikasi transaksinya sendiri demi integritas audit"
		}

		tx.Status = "VERIFIED"
		tx.VerifierName = fmt.Sprintf("%s (Bendahara II)", claims.FullName)
		tx.VerifierID = claims.UserID
		tx.VerifiedAt = time.Now().Format("2006-01-02 15:04 WIB")

		sqlQuery := `
			UPDATE portal_finance_transactions
			SET status = 'VERIFIED', verifier_name = $1, verifier_id = $2, verified_at = $3
			WHERE id = $4 AND status = 'DRAFT_PENDING' AND maker_id != $2
		`
		sqlArgs := []any{tx.VerifierName, tx.VerifierID, tx.VerifiedAt, id}
		return tx, sqlQuery, sqlArgs, 0, ""
	})
}

func VoidTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	claims, _ := r.Context().Value(middleware.UserContextKey).(*middleware.UserClaims)

	if claims == nil || claims.Role != "BENDAHARA_II" {
		writeFinanceError(w, http.StatusForbidden, "Akses ditolak: Hanya Bendahara II (Checker) yang memiliki wewenang untuk menolak transaksi kas")
		return
	}

	var req VoidRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFinanceError(w, http.StatusBadRequest, "Alasan penolakan / void wajib disertakan")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 1000 {
		writeFinanceError(w, http.StatusBadRequest, "Alasan penolakan wajib diisi dan maksimal 1000 karakter")
		return
	}

	mutateTransaction(w, r, id, func(tx TransactionDTO) (TransactionDTO, string, []any, int, string) {
		if tx.Status != "DRAFT_PENDING" {
			return tx, "", nil, http.StatusBadRequest, "Hanya transaksi draft (DRAFT_PENDING) yang dapat ditolak langsung; transaksi Sah (VERIFIED) harus melalui pengajuan pembatalan Maker-Checker"
		}

		tx.Status = "VOID"
		tx.VoidReason = req.Reason
		tx.VoidByName = fmt.Sprintf("%s (Bendahara II)", claims.FullName)

		sqlQuery := `
			UPDATE portal_finance_transactions
			SET status = 'VOID', void_reason = $1, void_by_name = $2
			WHERE id = $3 AND status = 'DRAFT_PENDING'
		`
		sqlArgs := []any{tx.VoidReason, tx.VoidByName, id}
		return tx, sqlQuery, sqlArgs, 0, ""
	})
}

// RequestVoidTransaction mengajukan pembatalan (soft delete) untuk transaksi yang berstatus "Sah" (VERIFIED)
func RequestVoidTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	claims, ok := requireBendaharaClaims(w, r, "Akses ditolak: Hanya Bendahara I atau Bendahara II yang dapat mengajukan pembatalan transaksi")
	if !ok {
		return
	}

	var req VoidRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFinanceError(w, http.StatusBadRequest, "Alasan pengajuan pembatalan wajib disertakan")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 1000 {
		writeFinanceError(w, http.StatusBadRequest, "Alasan pengajuan pembatalan wajib diisi dan maksimal 1000 karakter")
		return
	}

	mutateTransaction(w, r, id, func(tx TransactionDTO) (TransactionDTO, string, []any, int, string) {
		if tx.Status != "VERIFIED" {
			return tx, "", nil, http.StatusBadRequest, "Hanya transaksi berstatus 'Sah' (VERIFIED) yang dapat diajukan untuk dibatalkan"
		}

		tx.Status = "PENDING_VOID"
		tx.VoidReason = req.Reason
		tx.VoidRequesterID = claims.UserID
		tx.VoidRequesterName = fmt.Sprintf("%s (%s)", claims.FullName, claims.Role)

		sqlQuery := `
			UPDATE portal_finance_transactions
			SET status = 'PENDING_VOID', void_reason = $1, void_requester_name = $2, void_requester_id = $3
			WHERE id = $4 AND status = 'VERIFIED'
		`
		sqlArgs := []any{tx.VoidReason, tx.VoidRequesterName, tx.VoidRequesterID, id}
		return tx, sqlQuery, sqlArgs, 0, ""
	})
}

// ApproveVoidTransaction menyetujui permohonan pembatalan oleh Bendahara pasangannya (bendahara lain)
func ApproveVoidTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	claims, ok := requireBendaharaClaims(w, r, "Akses ditolak: Hanya Bendahara yang dapat memproses pengesahan pembatalan transaksi")
	if !ok {
		return
	}

	mutateTransaction(w, r, id, func(tx TransactionDTO) (TransactionDTO, string, []any, int, string) {
		if tx.Status != "PENDING_VOID" {
			return tx, "", nil, http.StatusBadRequest, "Transaksi tidak dalam status pengajuan pembatalan (PENDING_VOID)"
		}

		// Dual Control: Pengaju pembatalan TIDAK BOLEH mengesahkan pembatalannya sendiri
		if tx.VoidRequesterID == "" || claims.UserID == tx.VoidRequesterID {
			return tx, "", nil, http.StatusForbidden, "Prinsip Maker-Checker: Anda tidak dapat mengesahkan pengajuan pembatalan yang Anda buat sendiri. Pembatalan wajib diverifikasi oleh bendahara lain."
		}

		tx.Status = "VOID"
		tx.VoidByName = fmt.Sprintf("%s (%s)", claims.FullName, claims.Role)

		sqlQuery := `
			UPDATE portal_finance_transactions
			SET status = 'VOID', void_by_name = $1
			WHERE id = $2 AND status = 'PENDING_VOID' AND void_requester_id != $3
		`
		sqlArgs := []any{tx.VoidByName, id, claims.UserID}
		return tx, sqlQuery, sqlArgs, 0, ""
	})
}

// RejectVoidTransaction menolak permohonan pembatalan oleh Bendahara pasangannya dan mengembalikan status ke "Sah" (VERIFIED)
func RejectVoidTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	claims, ok := requireBendaharaClaims(w, r, "Akses ditolak: Hanya Bendahara yang dapat memproses permohonan pembatalan transaksi")
	if !ok {
		return
	}

	var req VoidRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeFinanceError(w, http.StatusBadRequest, "Format body permintaan tidak valid")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if len(req.Reason) > 1000 {
		writeFinanceError(w, http.StatusBadRequest, "Alasan penolakan maksimal 1000 karakter")
		return
	}

	mutateTransaction(w, r, id, func(tx TransactionDTO) (TransactionDTO, string, []any, int, string) {
		if tx.Status != "PENDING_VOID" {
			return tx, "", nil, http.StatusBadRequest, "Transaksi tidak dalam status pengajuan pembatalan (PENDING_VOID)"
		}

		// Dual Control: Pengaju pembatalan tidak boleh menolak review sendiri
		if tx.VoidRequesterID == "" || claims.UserID == tx.VoidRequesterID {
			return tx, "", nil, http.StatusForbidden, "Prinsip Maker-Checker: Penolakan permohonan pembatalan harus diputuskan oleh bendahara lain."
		}

		note := fmt.Sprintf("Permohonan pembatalan ditolak oleh %s (%s)", claims.FullName, claims.Role)
		if req.Reason != "" {
			note += fmt.Sprintf(": %s", req.Reason)
		}

		tx.Status = "VERIFIED"
		tx.VoidReason = note
		tx.VoidRequesterID = ""
		tx.VoidRequesterName = ""

		sqlQuery := `
			UPDATE portal_finance_transactions
			SET status = 'VERIFIED', void_reason = $1, void_requester_name = '', void_requester_id = ''
			WHERE id = $2 AND status = 'PENDING_VOID' AND void_requester_id != $3
		`
		sqlArgs := []any{note, id, claims.UserID}
		return tx, sqlQuery, sqlArgs, 0, ""
	})
}
