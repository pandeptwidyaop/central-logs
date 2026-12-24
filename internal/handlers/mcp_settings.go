package handlers

import (
	"strconv"
	"sync/atomic"

	"central-logs/internal/models"

	"github.com/gofiber/fiber/v2"
)

type MCPSettingsHandler struct {
	mcpEnabled  *atomic.Bool // Shared MCP enabled state (read by the /api/mcp/message route)
	settingRepo *models.SettingRepository
}

func NewMCPSettingsHandler(mcpEnabled *atomic.Bool, settingRepo *models.SettingRepository) *MCPSettingsHandler {
	return &MCPSettingsHandler{
		mcpEnabled:  mcpEnabled,
		settingRepo: settingRepo,
	}
}

type MCPStatusResponse struct {
	Enabled bool `json:"enabled"`
}

// GetMCPStatus handles GET /api/admin/mcp/status
func (h *MCPSettingsHandler) GetMCPStatus(c *fiber.Ctx) error {
	return c.JSON(MCPStatusResponse{
		Enabled: h.mcpEnabled.Load(),
	})
}

type ToggleMCPRequest struct {
	Enabled bool `json:"enabled"`
}

// ToggleMCP handles POST /api/admin/mcp/toggle.
// The new state is persisted so it survives restarts and upgrades.
func (h *MCPSettingsHandler) ToggleMCP(c *fiber.Ctx) error {
	var req ToggleMCPRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid request body",
		})
	}

	if h.settingRepo != nil {
		if err := h.settingRepo.Set(models.SettingMCPEnabled, strconv.FormatBool(req.Enabled)); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to save MCP setting",
			})
		}
	}

	h.mcpEnabled.Store(req.Enabled)

	return c.JSON(fiber.Map{
		"message": "MCP server toggled successfully",
		"enabled": h.mcpEnabled.Load(),
	})
}
