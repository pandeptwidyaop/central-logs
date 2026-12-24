package models

import (
	"database/sql"
	"errors"
	"time"
)

// Setting keys.
const (
	SettingMCPEnabled = "mcp_enabled"
)

// SettingRepository reads and writes key/value runtime settings.
type SettingRepository struct {
	db *sql.DB
}

func NewSettingRepository(db *sql.DB) *SettingRepository {
	return &SettingRepository{db: db}
}

// Get returns the value for key and whether it exists.
func (r *SettingRepository) Get(key string) (string, bool, error) {
	var value string
	err := r.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// Set inserts or updates the value for key.
func (r *SettingRepository) Set(key, value string) error {
	_, err := r.db.Exec(`
		INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, time.Now().UTC())
	return err
}

// GetBool returns the boolean value for key, or fallback when it is missing or invalid.
func (r *SettingRepository) GetBool(key string, fallback bool) (bool, error) {
	value, ok, err := r.Get(key)
	if err != nil || !ok {
		return fallback, err
	}
	return value == "true" || value == "1", nil
}
