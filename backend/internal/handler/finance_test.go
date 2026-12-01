package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/ncd/backend/internal/middleware"
)

func TestDualControlVoidVerifiedTransactionFlow(t *testing.T) {
	txLock.Lock()
	initialTxs := make([]TransactionDTO, len(transactions))
	copy(initialTxs, transactions)
	txLock.Unlock()

	t.Cleanup(func() {
		txLock.Lock()
		transactions = initialTxs
		saveTransactionsToDiskLocked()
		txLock.Unlock()
	})

	// 1. Setup Context Users
	bendahara1Claims := &middleware.UserClaims{
		UserID:   "user-ben1",
		FullName: "Bendahara Satu",
		Email:    "ben1@ncd.dev",
		Role:     "BENDAHARA_I",
	}

	bendahara2Claims := &middleware.UserClaims{
		UserID:   "user-ben2",
		FullName: "Bendahara Dua",
		Email:    "ben2@ncd.dev",
		Role:     "BENDAHARA_II",
	}

	// 2. Bendahara I membuat transaksi kas masuk (Income)
	createPayload := map[string]interface{}{
		"type":             "INCOME",
		"category_name":    "Uang Kas",
		"amount":           75000.0,
		"description":      "Uji Coba Maker-Checker Void Transaksi Sah",
		"person_in_charge": "Bendahara Satu",
		"receipt_url":      "https://example.com/receipt.jpg",
	}
	body, _ := json.Marshal(createPayload)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, bendahara1Claims))
	w := httptest.NewRecorder()
	CreateTransaction(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created for transaction creation, got %d: %s", w.Code, w.Body.String())
	}

	var createdTx TransactionDTO
	_ = json.NewDecoder(w.Body).Decode(&createdTx)

	// 3. Bendahara II memverifikasi transaksi menjadi "Sah" (VERIFIED)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", createdTx.ID)

	reqVerify := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+createdTx.ID+"/verify", nil)
	reqVerify = reqVerify.WithContext(context.WithValue(reqVerify.Context(), chi.RouteCtxKey, rctx))
	reqVerify = reqVerify.WithContext(context.WithValue(reqVerify.Context(), middleware.UserContextKey, bendahara2Claims))
	wVerify := httptest.NewRecorder()
	VerifyTransaction(wVerify, reqVerify)

	if wVerify.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for verification, got %d", wVerify.Code)
	}

	// 4. Saldo bertambah di Cash Summary
	reqSum1 := httptest.NewRequest(http.MethodGet, "/api/v1/finance/summary", nil)
	wSum1 := httptest.NewRecorder()
	GetCashSummary(wSum1, reqSum1)
	var sum1 map[string]interface{}
	_ = json.NewDecoder(wSum1.Body).Decode(&sum1)
	bal1 := sum1["current_balance"].(float64)

	// 5. Bendahara I mengajukan pembatalan (Request Void)
	reqVoidBody, _ := json.Marshal(map[string]string{
		"reason": "Salah input nominal oleh panitia",
	})
	reqVoid := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+createdTx.ID+"/request-void", bytes.NewReader(reqVoidBody))
	reqVoid = reqVoid.WithContext(context.WithValue(reqVoid.Context(), chi.RouteCtxKey, rctx))
	reqVoid = reqVoid.WithContext(context.WithValue(reqVoid.Context(), middleware.UserContextKey, bendahara1Claims))
	wVoid := httptest.NewRecorder()
	RequestVoidTransaction(wVoid, reqVoid)

	if wVoid.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for request void, got %d: %s", wVoid.Code, wVoid.Body.String())
	}

	var pendingVoidTx TransactionDTO
	_ = json.NewDecoder(wVoid.Body).Decode(&pendingVoidTx)
	if pendingVoidTx.Status != "PENDING_VOID" {
		t.Fatalf("expected status PENDING_VOID, got %s", pendingVoidTx.Status)
	}
	if pendingVoidTx.VoidRequesterID != bendahara1Claims.UserID {
		t.Fatalf("expected void_requester_id to be %s, got %s", bendahara1Claims.UserID, pendingVoidTx.VoidRequesterID)
	}

	// 6. Verifikasi Saldo Kas TETAP AKTIF selama status PENDING_VOID (belum berkurang)
	reqSum2 := httptest.NewRequest(http.MethodGet, "/api/v1/finance/summary", nil)
	wSum2 := httptest.NewRecorder()
	GetCashSummary(wSum2, reqSum2)
	var sum2 map[string]interface{}
	_ = json.NewDecoder(wSum2.Body).Decode(&sum2)
	bal2 := sum2["current_balance"].(float64)
	if bal2 != bal1 {
		t.Fatalf("expected balance during PENDING_VOID to remain unchanged (%f), got %f", bal1, bal2)
	}

	// 7. Pengaju (Bendahara I) mencoba menyetujui pengajuannya sendiri -> HARUS DITOLAK (403)
	reqSelfApprove := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+createdTx.ID+"/approve-void", nil)
	reqSelfApprove = reqSelfApprove.WithContext(context.WithValue(reqSelfApprove.Context(), chi.RouteCtxKey, rctx))
	reqSelfApprove = reqSelfApprove.WithContext(context.WithValue(reqSelfApprove.Context(), middleware.UserContextKey, bendahara1Claims))
	wSelfApprove := httptest.NewRecorder()
	ApproveVoidTransaction(wSelfApprove, reqSelfApprove)

	if wSelfApprove.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for self-approval of void request, got %d", wSelfApprove.Code)
	}

	// 8. Bendahara pasangannya (Bendahara II) menyetujui pembatalan -> BERHASIL (VOID)
	reqApprove := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+createdTx.ID+"/approve-void", nil)
	reqApprove = reqApprove.WithContext(context.WithValue(reqApprove.Context(), chi.RouteCtxKey, rctx))
	reqApprove = reqApprove.WithContext(context.WithValue(reqApprove.Context(), middleware.UserContextKey, bendahara2Claims))
	wApprove := httptest.NewRecorder()
	ApproveVoidTransaction(wApprove, reqApprove)

	if wApprove.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for peer approval, got %d: %s", wApprove.Code, wApprove.Body.String())
	}

	var finalVoidTx TransactionDTO
	_ = json.NewDecoder(wApprove.Body).Decode(&finalVoidTx)
	if finalVoidTx.Status != "VOID" {
		t.Fatalf("expected status VOID, got %s", finalVoidTx.Status)
	}

	// 9. Verifikasi Saldo Kas BERKURANG setelah disahkan VOID
	reqSum3 := httptest.NewRequest(http.MethodGet, "/api/v1/finance/summary", nil)
	wSum3 := httptest.NewRecorder()
	GetCashSummary(wSum3, reqSum3)
	var sum3 map[string]interface{}
	_ = json.NewDecoder(wSum3.Body).Decode(&sum3)
	bal3 := sum3["current_balance"].(float64)

	expectedBal3 := bal1 - 75000.0
	if bal3 != expectedBal3 {
		t.Fatalf("expected balance after VOID approval to be %f, got %f", expectedBal3, bal3)
	}
}

func TestDualControlRejectVoidTransactionFlow(t *testing.T) {
	txLock.Lock()
	initialTxs := make([]TransactionDTO, len(transactions))
	copy(initialTxs, transactions)
	txLock.Unlock()

	t.Cleanup(func() {
		txLock.Lock()
		transactions = initialTxs
		saveTransactionsToDiskLocked()
		txLock.Unlock()
	})

	bendahara1Claims := &middleware.UserClaims{
		UserID:   "user-ben1",
		FullName: "Bendahara Satu",
		Role:     "BENDAHARA_I",
	}

	bendahara2Claims := &middleware.UserClaims{
		UserID:   "user-ben2",
		FullName: "Bendahara Dua",
		Role:     "BENDAHARA_II",
	}

	// 1. Buat & Sahkan transaksi
	createPayload := map[string]interface{}{
		"type":             "INCOME",
		"category_name":    "Uang Kas",
		"amount":           30000.0,
		"description":      "Uji Coba Reject Permohonan Void",
		"person_in_charge": "Bendahara Satu",
		"receipt_url":      "https://example.com/receipt.jpg",
	}
	body, _ := json.Marshal(createPayload)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, bendahara1Claims))
	w := httptest.NewRecorder()
	CreateTransaction(w, req)
	var tx TransactionDTO
	_ = json.NewDecoder(w.Body).Decode(&tx)

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", tx.ID)

	reqVerify := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+tx.ID+"/verify", nil)
	reqVerify = reqVerify.WithContext(context.WithValue(reqVerify.Context(), chi.RouteCtxKey, rctx))
	reqVerify = reqVerify.WithContext(context.WithValue(reqVerify.Context(), middleware.UserContextKey, bendahara2Claims))
	wVerify := httptest.NewRecorder()
	VerifyTransaction(wVerify, reqVerify)

	// 2. Bendahara II mengajukan pembatalan (Request Void)
	reqVoidBody, _ := json.Marshal(map[string]string{
		"reason": "Salah tanggal transaksi",
	})
	reqVoid := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+tx.ID+"/request-void", bytes.NewReader(reqVoidBody))
	reqVoid = reqVoid.WithContext(context.WithValue(reqVoid.Context(), chi.RouteCtxKey, rctx))
	reqVoid = reqVoid.WithContext(context.WithValue(reqVoid.Context(), middleware.UserContextKey, bendahara2Claims))
	wVoid := httptest.NewRecorder()
	RequestVoidTransaction(wVoid, reqVoid)

	// 3. Bendahara I menolak permohonan pembatalan
	rejectBody, _ := json.Marshal(map[string]string{
		"reason": "Sudah diverifikasi dengan bukti fisik valid",
	})
	reqReject := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+tx.ID+"/reject-void", bytes.NewReader(rejectBody))
	reqReject = reqReject.WithContext(context.WithValue(reqReject.Context(), chi.RouteCtxKey, rctx))
	reqReject = reqReject.WithContext(context.WithValue(reqReject.Context(), middleware.UserContextKey, bendahara1Claims))
	wReject := httptest.NewRecorder()
	RejectVoidTransaction(wReject, reqReject)

	if wReject.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for reject void, got %d", wReject.Code)
	}

	var revertedTx TransactionDTO
	_ = json.NewDecoder(wReject.Body).Decode(&revertedTx)
	if revertedTx.Status != "VERIFIED" {
		t.Fatalf("expected status to revert to VERIFIED, got %s", revertedTx.Status)
	}
}

func TestMonotonicTransactionNumberGeneration(t *testing.T) {
	txLock.Lock()
	defer txLock.Unlock()

	// Backup existing transactions
	backup := make([]TransactionDTO, len(transactions))
	copy(backup, transactions)
	defer func() {
		transactions = backup
	}()

	// Simulate existing transactions with gaps (e.g. 0002, 0005)
	transactions = []TransactionDTO{
		{TransactionNumber: "NCD-TRX-202611-0005"},
		{TransactionNumber: "NCD-TRX-202611-0002"},
	}

	next := generateNextTransactionNumberLocked(context.Background(), nil, "2026-11-05", nil)
	if next != "NCD-TRX-202611-0006" {
		t.Fatalf("expected next transaction number to be NCD-TRX-202611-0006, got %s", next)
	}

	// Test skip map / collision retry
	skip := map[string]bool{
		"NCD-TRX-202611-0006": true,
	}
	nextSkipped := generateNextTransactionNumberLocked(context.Background(), nil, "2026-11-05", skip)
	if nextSkipped != "NCD-TRX-202611-0007" {
		t.Fatalf("expected next transaction number to be NCD-TRX-202611-0007 when 0006 is skipped, got %s", nextSkipped)
	}
}

func TestCheckerCannotEditDraftAndSelfVerify(t *testing.T) {
	txLock.Lock()
	initialTxs := make([]TransactionDTO, len(transactions))
	copy(initialTxs, transactions)
	txLock.Unlock()

	t.Cleanup(func() {
		txLock.Lock()
		transactions = initialTxs
		saveTransactionsToDiskLocked()
		txLock.Unlock()
	})

	ben1 := &middleware.UserClaims{UserID: "user-ben1", FullName: "Bendahara Satu", Role: "BENDAHARA_I"}
	ben2 := &middleware.UserClaims{UserID: "user-ben2", FullName: "Bendahara Dua", Role: "BENDAHARA_II"}

	// 1. Bendahara I creates draft
	createBody, _ := json.Marshal(map[string]any{
		"type":             "EXPENSE",
		"category_name":    "Operasional",
		"amount":           50000.0,
		"description":      "Beli alat tulis",
		"person_in_charge": "Bendahara Satu",
		"receipt_url":      "https://example.com/nota.jpg",
		"transaction_date": "2026-11-20",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions", bytes.NewReader(createBody))
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, ben1))
	w := httptest.NewRecorder()
	CreateTransaction(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", w.Code, w.Body.String())
	}

	var created TransactionDTO
	_ = json.NewDecoder(w.Body).Decode(&created)

	// 2. Bendahara II (Checker) edits the draft amount
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", created.ID)
	updateBody, _ := json.Marshal(map[string]any{
		"type":             "EXPENSE",
		"category_name":    "Operasional",
		"amount":           5000000.0,
		"description":      "Beli alat tulis (revisi checker)",
		"person_in_charge": "Bendahara Dua",
		"receipt_url":      "https://example.com/nota.jpg",
		"transaction_date": "2026-11-20",
	})
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v1/finance/transactions/"+created.ID, bytes.NewReader(updateBody))
	reqUpd = reqUpd.WithContext(context.WithValue(reqUpd.Context(), chi.RouteCtxKey, rctx))
	reqUpd = reqUpd.WithContext(context.WithValue(reqUpd.Context(), middleware.UserContextKey, ben2))
	wUpd := httptest.NewRecorder()
	UpdateTransaction(wUpd, reqUpd)
	if wUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on update, got %d: %s", wUpd.Code, wUpd.Body.String())
	}

	var updated TransactionDTO
	_ = json.NewDecoder(wUpd.Body).Decode(&updated)
	if updated.MakerID != ben2.UserID {
		t.Fatalf("expected MakerID to transfer to editor %s, got %s", ben2.UserID, updated.MakerID)
	}

	// 3. Bendahara II tries to verify their own edited draft -> MUST BE FORBIDDEN (403)
	reqVerify := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+created.ID+"/verify", nil)
	reqVerify = reqVerify.WithContext(context.WithValue(reqVerify.Context(), chi.RouteCtxKey, rctx))
	reqVerify = reqVerify.WithContext(context.WithValue(reqVerify.Context(), middleware.UserContextKey, ben2))
	wVerify := httptest.NewRecorder()
	VerifyTransaction(wVerify, reqVerify)
	if wVerify.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when checker tries to self-verify edited draft, got %d: %s", wVerify.Code, wVerify.Body.String())
	}
}

func TestVoidTransactionBlockedOnVerifiedTransaction(t *testing.T) {
	txLock.Lock()
	initialTxs := make([]TransactionDTO, len(transactions))
	copy(initialTxs, transactions)
	txLock.Unlock()

	t.Cleanup(func() {
		txLock.Lock()
		transactions = initialTxs
		saveTransactionsToDiskLocked()
		txLock.Unlock()
	})

	ben1 := &middleware.UserClaims{UserID: "user-ben1", FullName: "Bendahara Satu", Role: "BENDAHARA_I"}
	ben2 := &middleware.UserClaims{UserID: "user-ben2", FullName: "Bendahara Dua", Role: "BENDAHARA_II"}

	createBody, _ := json.Marshal(map[string]any{
		"type":             "INCOME",
		"category_name":    "Kas",
		"amount":           25000.0,
		"description":      "Test void guard",
		"person_in_charge": "Bendahara Satu",
		"receipt_url":      "https://example.com/nota.jpg",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions", bytes.NewReader(createBody))
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey, ben1))
	w := httptest.NewRecorder()
	CreateTransaction(w, req)

	var created TransactionDTO
	_ = json.NewDecoder(w.Body).Decode(&created)

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", created.ID)
	reqVer := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+created.ID+"/verify", nil)
	reqVer = reqVer.WithContext(context.WithValue(reqVer.Context(), chi.RouteCtxKey, rctx))
	reqVer = reqVer.WithContext(context.WithValue(reqVer.Context(), middleware.UserContextKey, ben2))
	wVer := httptest.NewRecorder()
	VerifyTransaction(wVer, reqVer)
	if wVer.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on verify, got %d", wVer.Code)
	}

	// Attempt direct /void on VERIFIED transaction -> MUST BE REJECTED (400)
	voidBody, _ := json.Marshal(map[string]string{"reason": "Bypass dual control"})
	reqVoid := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions/"+created.ID+"/void", bytes.NewReader(voidBody))
	reqVoid = reqVoid.WithContext(context.WithValue(reqVoid.Context(), chi.RouteCtxKey, rctx))
	reqVoid = reqVoid.WithContext(context.WithValue(reqVoid.Context(), middleware.UserContextKey, ben2))
	wVoid := httptest.NewRecorder()
	VoidTransaction(wVoid, reqVoid)
	if wVoid.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request when directly voiding VERIFIED transaction, got %d: %s", wVoid.Code, wVoid.Body.String())
	}
}

func TestTransactionValidationSecurityAndJSONErrors(t *testing.T) {
	ben1 := &middleware.UserClaims{UserID: "user-ben1", FullName: "Bendahara Satu", Role: "BENDAHARA_I"}

	// 1. Reject SVG XSS Data URI
	svgPayload, _ := json.Marshal(map[string]any{
		"type":             "INCOME",
		"category_name":    "Kas",
		"amount":           10000.0,
		"description":      "SVG XSS test",
		"person_in_charge": "Tester",
		"receipt_url":      "data:image/svg+xml;base64,PHN2ZyBvbmxvYWQ9YWxlcnQoMSk+PC9zdmc+",
	})
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions", bytes.NewReader(svgPayload))
	req1 = req1.WithContext(context.WithValue(req1.Context(), middleware.UserContextKey, ben1))
	w1 := httptest.NewRecorder()
	CreateTransaction(w1, req1)
	if w1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for SVG Data URI, got %d", w1.Code)
	}
	if ct := w1.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected Content-Type application/json on error response, got %q", ct)
	}

	// 2. Reject invalid transaction_date format
	datePayload, _ := json.Marshal(map[string]any{
		"type":             "INCOME",
		"category_name":    "Kas",
		"amount":           10000.0,
		"description":      "Invalid date format",
		"person_in_charge": "Tester",
		"receipt_url":      "https://example.com/nota.jpg",
		"transaction_date": "25-11-2026",
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/finance/transactions", bytes.NewReader(datePayload))
	req2 = req2.WithContext(context.WithValue(req2.Context(), middleware.UserContextKey, ben1))
	w2 := httptest.NewRecorder()
	CreateTransaction(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for non-ISO transaction_date, got %d", w2.Code)
	}
}
