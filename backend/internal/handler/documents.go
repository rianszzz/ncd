package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ncd/backend/internal/middleware"
	"github.com/ncd/backend/internal/storage"
)

type OrganizationDocument struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Date      string    `json:"date"`
	Category  string    `json:"category"` // NOTULENSI, SOP, ARSIP, PANDUAN
	Summary   string    `json:"summary"`
	ContentMD string    `json:"content_md"`
	FileLink  string    `json:"file_link,omitempty"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const documentsFileName = "documents.json"

var (
	docLock  sync.RWMutex
	docsList = []OrganizationDocument{}
)

func loadDocsFromDisk() {
	docLock.Lock()
	defer docLock.Unlock()

	var loaded []OrganizationDocument
	if err := storage.LoadJSON(documentsFileName, &loaded); err == nil {
		docsList = loaded
		return
	}
	docsList = []OrganizationDocument{}
	saveDocsToDiskLocked()
}

func saveDocsToDiskLocked() {
	_ = storage.SaveJSON(documentsFileName, docsList)
}

func init() {
	loadDocsFromDisk()
}

// InitDocumentsDB creates the PostgreSQL table for organization documents if not existing.
func InitDocumentsDB(pool *pgxpool.Pool) {
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	createTableQuery := `
	CREATE TABLE IF NOT EXISTS portal_documents (
		id VARCHAR(100) PRIMARY KEY,
		title VARCHAR(255) NOT NULL,
		date VARCHAR(50) NOT NULL,
		category VARCHAR(50) NOT NULL,
		summary TEXT NOT NULL,
		content_md TEXT NOT NULL,
		file_link TEXT DEFAULT '',
		author VARCHAR(150) NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_portal_documents_created ON portal_documents(created_at DESC);
	`
	if _, err := pool.Exec(ctx, createTableQuery); err != nil {
		return
	}

	// Dual-Sync Auto-Seed: carry over any local-only docs from before the DB existed
	docLock.RLock()
	toSeed := make([]OrganizationDocument, len(docsList))
	copy(toSeed, docsList)
	docLock.RUnlock()

	for _, d := range toSeed {
		_, _ = pool.Exec(ctx, `
			INSERT INTO portal_documents (id, title, date, category, summary, content_md, file_link, author, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (id) DO NOTHING
		`, d.ID, d.Title, d.Date, d.Category, d.Summary, d.ContentMD, d.FileLink, d.Author, d.CreatedAt, d.UpdatedAt)
	}

	SyncDocumentsFromDB(ctx, pool)
}

// SyncDocumentsFromDB loads documents from PostgreSQL into memory and disk cache.
func SyncDocumentsFromDB(ctx context.Context, pool *pgxpool.Pool) {
	if pool == nil {
		return
	}

	rows, err := pool.Query(ctx, `
		SELECT id, title, date, category, summary, content_md, file_link, author, created_at, updated_at
		FROM portal_documents
		ORDER BY created_at DESC
	`)
	if err != nil {
		return
	}
	defer rows.Close()

	loaded := []OrganizationDocument{}
	for rows.Next() {
		var d OrganizationDocument
		if err := rows.Scan(&d.ID, &d.Title, &d.Date, &d.Category, &d.Summary, &d.ContentMD, &d.FileLink, &d.Author, &d.CreatedAt, &d.UpdatedAt); err == nil {
			loaded = append(loaded, d)
		}
	}

	docLock.Lock()
	docsList = loaded
	saveDocsToDiskLocked()
	docLock.Unlock()
}

// ListDocuments mengembalikan daftar dokumen & notulensi organisasi
func ListDocuments(w http.ResponseWriter, r *http.Request) {
	if DBPool != nil {
		SyncDocumentsFromDB(r.Context(), DBPool)
	}

	docLock.RLock()
	defer docLock.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(docsList)
}

// CreateDocument menambahkan dokumen/notulensi baru (Sekretaris, Super Admin, God Admin)
func CreateDocument(w http.ResponseWriter, r *http.Request) {
	claims, ok := r.Context().Value(middleware.UserContextKey).(*middleware.UserClaims)
	if !ok || claims == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req OrganizationDocument
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		http.Error(w, "Judul dokumen wajib diisi", http.StatusBadRequest)
		return
	}

	if req.ID == "" {
		req.ID = fmt.Sprintf("doc-%s", uuid.New().String()[:8])
	}
	if req.Date == "" {
		req.Date = time.Now().Format("2006-01-02")
	}
	if req.Category == "" {
		req.Category = "NOTULENSI"
	}
	authorName := claims.FullName
	if authorName == "" {
		authorName = claims.Email
	}
	req.Author = fmt.Sprintf("%s (%s)", authorName, claims.Role)
	req.CreatedAt = time.Now()
	req.UpdatedAt = time.Now()

	if DBPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, err := DBPool.Exec(ctx, `
			INSERT INTO portal_documents (id, title, date, category, summary, content_md, file_link, author, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`, req.ID, req.Title, req.Date, req.Category, req.Summary, req.ContentMD, req.FileLink, req.Author, req.CreatedAt, req.UpdatedAt)
		if err != nil {
			http.Error(w, `{"error":"Gagal menyimpan dokumen ke database"}`, http.StatusInternalServerError)
			return
		}
	}

	docLock.Lock()
	docsList = append([]OrganizationDocument{req}, docsList...)
	saveDocsToDiskLocked()
	docLock.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(req)
}

// DeleteDocument menghapus dokumen/notulensi
func DeleteDocument(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "ID dokumen wajib disertakan", http.StatusBadRequest)
		return
	}

	if DBPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, _ = DBPool.Exec(ctx, "DELETE FROM portal_documents WHERE id = $1", id)
	}

	docLock.Lock()
	defer docLock.Unlock()

	found := false
	updated := make([]OrganizationDocument, 0, len(docsList))
	for _, d := range docsList {
		if d.ID == id {
			found = true
			continue
		}
		updated = append(updated, d)
	}

	if !found && DBPool == nil {
		http.Error(w, "Dokumen tidak ditemukan", http.StatusNotFound)
		return
	}

	docsList = updated
	saveDocsToDiskLocked()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":  "success",
		"message": "Dokumen berhasil dihapus",
	})
}
