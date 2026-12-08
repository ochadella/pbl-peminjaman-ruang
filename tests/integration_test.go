package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ochadella/pbl-peminjaman-ruang/route"
)

type apiResp struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func TestIntegration_EndpointFlow(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("skip integration test: TEST_DATABASE_URL belum diatur")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("gagal connect ke test database: %v", err)
	}
	defer db.Close()

	if err := db.Ping(ctx); err != nil {
		t.Fatalf("test database tidak bisa diakses: %v", err)
	}

	// Pastikan database yang digunakan benar-benar pbl_test.
	var databaseName string
	if err := db.QueryRow(ctx, "SELECT current_database()").Scan(&databaseName); err != nil {
		t.Fatalf("gagal memeriksa nama database: %v", err)
	}

	if databaseName != "pbl_test" {
		t.Fatalf("pengujian dibatalkan: database harus pbl_test, bukan %s", databaseName)
	}

	if err := runMigrations(ctx, db); err != nil {
		t.Fatalf("gagal menjalankan migrasi: %v", err)
	}

	if err := resetData(ctx, db); err != nil {
		t.Fatalf("gagal reset data test: %v", err)
	}

	jwtSecret := "integration-secret"
	app := fiber.New()
	route.SetupRoutes(app, db, jwtSecret)

	// health
	status, body := doJSON(t, app, http.MethodGet, "/api/v1/health", "", nil)
	if status != http.StatusOK {
		t.Fatalf("health gagal: status=%d body=%s", status, body.Message)
	}

	// register mahasiswa
	n := time.Now().UnixNano()
	email := fmt.Sprintf("itest_%d@unair.test", n)
	reg := map[string]any{
		"nim_nip":  fmt.Sprintf("9%d", n%100000000),
		"name":     "Integration User",
		"email":    email,
		"password": "password123",
	}
	status, body = doJSON(t, app, http.MethodPost, "/api/v1/auth/register", "", reg)
	if status != http.StatusCreated || !body.Success {
		t.Fatalf("register gagal: status=%d message=%s", status, body.Message)
	}

	// login
	status, body = doJSON(t, app, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"email": email, "password": "password123",
	})
	if status != http.StatusOK || !body.Success {
		t.Fatalf("login gagal: status=%d message=%s", status, body.Message)
	}
	var loginData struct {
		Token string `json:"token"`
	}
	mustUnmarshal(t, body.Data, &loginData)
	if loginData.Token == "" {
		t.Fatalf("token kosong")
	}
	auth := "Bearer " + loginData.Token

	// me
	status, body = doJSON(t, app, http.MethodGet, "/api/v1/auth/me", auth, nil)
	if status != http.StatusOK || !body.Success {
		t.Fatalf("me gagal: status=%d message=%s", status, body.Message)
	}

	// rooms
	status, body = doJSON(t, app, http.MethodGet, "/api/v1/rooms", auth, nil)
	if status != http.StatusOK || !body.Success {
		t.Fatalf("list rooms gagal: status=%d message=%s", status, body.Message)
	}
	var rooms []struct {
		ID       int64 `json:"id"`
		IsActive bool  `json:"is_active"`
	}
	mustUnmarshal(t, body.Data, &rooms)
	if len(rooms) == 0 {
		t.Fatalf("rooms kosong, pastikan seed/migrasi room ada")
	}
	roomID := rooms[0].ID

	// create booking (jam valid: besok 09:00-10:00 WIB -> simpan sebagai UTC agar konsisten dengan time.Parse RFC3339)
	start := nextWeekdayMorning()
	end := start.Add(1 * time.Hour)
	status, body = doJSON(t, app, http.MethodPost, "/api/v1/bookings", auth, map[string]any{
		"room_id":           roomID,
		"start_at":          start.Format(time.RFC3339),
		"end_at":            end.Format(time.RFC3339),
		"purpose":           "Diskusi kelompok",
		"participant_count": 4,
	})
	if status != http.StatusCreated || !body.Success {
		t.Fatalf("create booking gagal: status=%d message=%s data=%s", status, body.Message, string(body.Data))
	}
	var booking struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	mustUnmarshal(t, body.Data, &booking)
	if booking.ID == 0 || booking.Status != "booked" {
		t.Fatalf("booking tidak valid: %+v", booking)
	}

	// list mine
	status, body = doJSON(t, app, http.MethodGet, "/api/v1/bookings/me", auth, nil)
	if status != http.StatusOK || !body.Success {
		t.Fatalf("list my bookings gagal: status=%d message=%s", status, body.Message)
	}

	// cancel
	status, body = doJSON(t, app, http.MethodPatch, fmt.Sprintf("/api/v1/bookings/%d/cancel", booking.ID), auth, nil)
	if status != http.StatusOK || !body.Success {
		t.Fatalf("cancel booking gagal: status=%d message=%s", status, body.Message)
	}
}

func doJSON(t *testing.T, app *fiber.App, method, path, auth string, payload any) (int, apiResp) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var resp apiResp
	_ = json.Unmarshal(raw, &resp)
	return res.StatusCode, resp
}

func mustUnmarshal(t *testing.T, data json.RawMessage, v any) {
	t.Helper()
	if len(data) == 0 {
		t.Fatalf("response data kosong")
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("unmarshal data: %v; data=%s", err, string(data))
	}
}

func runMigrations(ctx context.Context, db *pgxpool.Pool) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	// tests dijalankan dari folder tests atau root; cari folder migrations
	migrationsDir := filepath.Join(root, "migrations")
	if _, err := os.Stat(migrationsDir); err != nil {
		migrationsDir = filepath.Join(root, "..", "migrations")
	}
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.up.sql"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("read %s: %w", filepath.Base(f), err)
		}
		if _, err := db.Exec(ctx, string(b)); err != nil {
			return fmt.Errorf("exec %s: %w", filepath.Base(f), err)
		}
	}
	// seed (opsional, aman karena ON CONFLICT DO NOTHING)
	seed := filepath.Join(migrationsDir, "seed.sql")
	if b, err := os.ReadFile(seed); err == nil {
		if _, err := db.Exec(ctx, string(b)); err != nil {
			return fmt.Errorf("exec seed.sql: %w", err)
		}
	}
	return nil
}

func resetData(ctx context.Context, db *pgxpool.Pool) error {
	// bersihkan data transaksi test, pertahankan master seed
	stmts := []string{
		"DELETE FROM violations",
		"DELETE FROM bookings",
		"DELETE FROM users WHERE email LIKE 'itest_%@unair.test' OR nim_nip LIKE '9%' AND email LIKE 'itest_%'",
	}
	for _, s := range stmts {
		if _, err := db.Exec(ctx, s); err != nil {
			// tabel mungkin belum ada saat pertama kali; abaikan error spesifik? jangan.
			return err
		}
	}
	// pastikan ada minimal 1 room aktif
	var n int
	if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM rooms WHERE is_active = true").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		_, err := db.Exec(ctx, `INSERT INTO rooms (code,name,location,capacity,is_active) VALUES ('TEST-ROOM','Ruang Test','Lantai 1',5,true) ON CONFLICT DO NOTHING`)
		return err
	}
	return nil
}

func nextWeekdayMorning() time.Time {
	// Pilih hari kerja berikutnya (Senin-Jumat) jam 09:00 WIB.
	wib := time.FixedZone("WIB", 7*3600)
	now := time.Now().In(wib)
	d := now.AddDate(0, 0, 1)
	for {
		wd := d.Weekday()
		if wd != time.Sunday && wd != time.Saturday {
			break
		}
		d = d.AddDate(0, 0, 1)
	}
	return time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, wib)
}
