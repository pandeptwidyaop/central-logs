package migrations

import "database/sql"

// CreateSettingsTable stores runtime settings that must survive restarts
// (for example whether the MCP server is enabled).
type CreateSettingsTable struct{}

func (m *CreateSettingsTable) Name() string {
	return "20261224000001_create_settings_table"
}

func (m *CreateSettingsTable) Up(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)
	return err
}

func (m *CreateSettingsTable) Down(tx *sql.Tx) error {
	_, err := tx.Exec("DROP TABLE IF EXISTS settings")
	return err
}
