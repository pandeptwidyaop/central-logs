package handlers_test

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"central-logs/internal/database"
	"central-logs/internal/database/migrations"
	"central-logs/internal/handlers"
	"central-logs/internal/models"

	"github.com/gofiber/fiber/v2"
)

func newSettingsDB(t *testing.T) *sql.DB {
	db := database.NewTestDB(t)
	db.SetMaxOpenConns(1) // ":memory:" is per connection
	database.RunTestMigrationsWithCleanup(t, db, migrations.GetAll())
	return db
}

// Regression: the MCP toggle lived only in memory and was lost on every restart.
func TestMCPSettings_TogglePersists(t *testing.T) {
	db := newSettingsDB(t)
	repo := models.NewSettingRepository(db)

	var enabled atomic.Bool
	h := handlers.NewMCPSettingsHandler(&enabled, repo)
	app := fiber.New()
	app.Post("/toggle", h.ToggleMCP)

	req := httptest.NewRequest(http.MethodPost, "/toggle", bytes.NewBufferString(`{"enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("toggle failed: err=%v status=%v", err, resp.StatusCode)
	}
	if !enabled.Load() {
		t.Fatal("expected in-memory state enabled")
	}

	// Simulate a restart: a fresh state read from the database.
	persisted, err := repo.GetBool(models.SettingMCPEnabled, false)
	if err != nil {
		t.Fatalf("GetBool: %v", err)
	}
	if !persisted {
		t.Fatal("expected mcp_enabled=true to be persisted")
	}

	req = httptest.NewRequest(http.MethodPost, "/toggle", bytes.NewBufferString(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	if resp, _ := app.Test(req); resp.StatusCode != http.StatusOK {
		t.Fatalf("toggle off failed: %d", resp.StatusCode)
	}
	if persisted, _ := repo.GetBool(models.SettingMCPEnabled, true); persisted {
		t.Fatal("expected mcp_enabled=false to be persisted")
	}
}

func TestSettingRepository_MissingKeyUsesFallback(t *testing.T) {
	repo := models.NewSettingRepository(newSettingsDB(t))
	if v, err := repo.GetBool("does_not_exist", true); err != nil || !v {
		t.Fatalf("expected fallback true, got %v err=%v", v, err)
	}
}
