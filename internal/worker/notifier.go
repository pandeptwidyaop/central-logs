package worker

import (
	"bytes"
	"central-logs/internal/config"
	"central-logs/internal/models"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultTelegramBaseURL = "https://api.telegram.org"

	// Telegram's hard limit is 4096 UTF-16 code units. We budget in runes
	// (a conservative proxy: every rune is at most 2 UTF-16 units) and stay
	// well under the hard limit so HTML tags added after truncation never push
	// us over.
	telegramMaxMessageRunes = 4000

	telegramMaxSendAttempts  = 3
	telegramMaxRetryWait     = 30 * time.Second
	telegramMaxStackFrames   = 5
	telegramMaxFieldRunes    = 500
	telegramBurstWindow      = 60 * time.Second
	telegramTruncationNotice = "\n… (truncated, see central-logs)"
)

// burstEntry tracks a window of suppressed duplicate notifications for a
// single channel+level+message key.
type burstEntry struct {
	channel  *models.Channel
	logEntry *models.Log
	extra    int
}

// Notifier handles sending notifications to various channels
type Notifier struct {
	channelRepo     *models.ChannelRepository
	client          *http.Client
	config          *config.Config
	telegramBaseURL string

	ctx    context.Context
	cancel context.CancelFunc

	burstMu     sync.Mutex
	burstState  map[string]*burstEntry
	burstWindow time.Duration
}

// NewNotifier creates a new notification worker
func NewNotifier(channelRepo *models.ChannelRepository, cfg *config.Config) *Notifier {
	ctx, cancel := context.WithCancel(context.Background())
	return &Notifier{
		channelRepo: channelRepo,
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
		config:          cfg,
		telegramBaseURL: defaultTelegramBaseURL,
		ctx:             ctx,
		cancel:          cancel,
		burstState:      make(map[string]*burstEntry),
		burstWindow:     telegramBurstWindow,
	}
}

// Shutdown cancels any in-flight retry waits so the process can exit cleanly.
func (n *Notifier) Shutdown() {
	n.cancel()
}

// ProcessLog processes a log entry and sends notifications if needed
func (n *Notifier) ProcessLog(logEntry *models.Log) {
	// Get all active channels for this project
	channels, err := n.channelRepo.GetByProjectID(logEntry.ProjectID)
	if err != nil {
		log.Printf("Failed to get channels for project %s: %v", logEntry.ProjectID, err)
		return
	}

	// Process each active channel
	for _, channel := range channels {
		if !channel.IsActive {
			continue
		}

		// Check if log level meets minimum level
		if !meetsMinLevel(logEntry.Level, channel.MinLevel) {
			continue
		}

		// Send notification based on channel type
		switch channel.Type {
		case models.ChannelTypeTelegram:
			go n.sendTelegram(channel, logEntry)
		case models.ChannelTypeDiscord:
			go n.sendDiscord(channel, logEntry)
		case models.ChannelTypePush:
			go n.sendPush(channel, logEntry)
		}
	}
}

// sendTelegram sends a notification to Telegram, aggregating bursts of
// identical errors so a single channel can't be flooded by a repeated error.
func (n *Notifier) sendTelegram(channel *models.Channel, logEntry *models.Log) {
	key := burstKey(channel.ID, logEntry.Level, logEntry.Message)
	if n.shouldSuppressForBurst(key, channel, logEntry) {
		return
	}
	n.deliverTelegram(channel, logEntry, 0)
}

// shouldSuppressForBurst returns true if this message is a duplicate arriving
// within an already-open aggregation window (and should NOT be sent now).
// The first occurrence opens the window and is sent immediately; a timer
// flushes a single summary message when the window closes.
func (n *Notifier) shouldSuppressForBurst(key string, channel *models.Channel, logEntry *models.Log) bool {
	n.burstMu.Lock()
	defer n.burstMu.Unlock()

	if entry, exists := n.burstState[key]; exists {
		entry.extra++
		return true
	}

	n.burstState[key] = &burstEntry{channel: channel, logEntry: logEntry}
	time.AfterFunc(n.burstWindow, func() {
		n.flushBurst(key)
	})
	return false
}

func (n *Notifier) flushBurst(key string) {
	n.burstMu.Lock()
	entry, exists := n.burstState[key]
	if exists {
		delete(n.burstState, key)
	}
	n.burstMu.Unlock()

	if !exists || entry.extra <= 0 {
		return
	}

	n.deliverTelegram(entry.channel, entry.logEntry, entry.extra)
}

func burstKey(channelID string, level models.LogLevel, message string) string {
	return channelID + "|" + string(level) + "|" + normalizeForDedupe(message)
}

var digitsPattern = regexp.MustCompile(`\d+`)

// normalizeForDedupe collapses runs of digits so errors that differ only by
// an ID, timestamp, or count still dedupe to the same burst key.
func normalizeForDedupe(s string) string {
	return digitsPattern.ReplaceAllString(s, "#")
}

// deliverTelegram builds the message and performs the actual HTTP delivery,
// including retry-on-429 and fallback-to-plain-text-on-parse-error. extraCount
// > 0 means this is a burst follow-up summary rather than the original log.
func (n *Notifier) deliverTelegram(channel *models.Channel, logEntry *models.Log, extraCount int) {
	botToken, chatID, ok := n.resolveTelegramCreds(channel)
	if !ok {
		return
	}

	var text string
	if extraCount > 0 {
		text = n.formatBurstSummary(logEntry, extraCount)
	} else {
		text = n.formatLogMessage(logEntry)
	}

	if err := n.sendTelegramMessage(botToken, chatID, text, "HTML"); err != nil {
		log.Printf("Failed to deliver Telegram notification for channel %s: %v", channel.ID, err)
		return
	}

	log.Printf("Sent Telegram notification for log %s to channel %s", logEntry.ID, channel.Name)
}

func (n *Notifier) resolveTelegramCreds(channel *models.Channel) (botToken, chatID string, ok bool) {
	botToken, hasToken := channel.Config["bot_token"].(string)
	if !hasToken || botToken == "" {
		botToken = n.config.Telegram.BotToken
		if botToken == "" {
			log.Printf("No bot_token configured for channel %s and no global bot_token in config", channel.ID)
			return "", "", false
		}
	}

	chatID, hasChatID := channel.Config["chat_id"].(string)
	if !hasChatID || chatID == "" {
		log.Printf("Invalid chat_id for channel %s", channel.ID)
		return "", "", false
	}

	return botToken, chatID, true
}

// formatLogMessage renders the HTML-formatted notification body for a log
// entry, keeping the total under telegramMaxMessageRunes.
func (n *Notifier) formatLogMessage(logEntry *models.Log) string {
	emoji := getLogEmoji(logEntry.Level)
	header := fmt.Sprintf(
		"%s <b>%s</b>\n\n<b>Message:</b> %s\n<b>Source:</b> %s\n<b>Time:</b> %s",
		emoji,
		html.EscapeString(string(logEntry.Level)),
		html.EscapeString(logEntry.Message),
		html.EscapeString(logEntry.Source),
		logEntry.Timestamp.Format("2006-01-02 15:04:05"),
	)

	text := truncateRunes(header, telegramMaxMessageRunes)

	metadataJSON := n.formatMetadata(logEntry)
	if metadataJSON == "" {
		return text
	}

	const wrapperOverhead = len("\n\n<b>Metadata:</b>\n<pre></pre>")
	budget := telegramMaxMessageRunes - len([]rune(text)) - wrapperOverhead
	if budget <= 0 {
		return text
	}

	metadataBlock := truncateMetadataBlock(metadataJSON, budget)
	return text + fmt.Sprintf("\n\n<b>Metadata:</b>\n<pre>%s</pre>", metadataBlock)
}

func (n *Notifier) formatBurstSummary(logEntry *models.Log, extraCount int) string {
	emoji := getLogEmoji(logEntry.Level)
	summary := fmt.Sprintf(
		"%s <b>%s</b>\n\n×%d more occurrences of: %s\nin the last %s",
		emoji,
		html.EscapeString(string(logEntry.Level)),
		extraCount,
		html.EscapeString(logEntry.Message),
		n.burstWindow,
	)
	return truncateRunes(summary, telegramMaxMessageRunes)
}

// formatMetadata returns the indented JSON for the log's metadata after
// stripping the exception message (if it duplicates the log message) and
// trimming stack traces / long string values. Returns "" if there is no
// metadata left to show.
func (n *Notifier) formatMetadata(logEntry *models.Log) string {
	if len(logEntry.Metadata) == 0 {
		return ""
	}

	cleaned := sanitizeMetadata(logEntry.Metadata, logEntry.Message)
	if len(cleaned) == 0 {
		return ""
	}

	metadataStr, err := json.MarshalIndent(cleaned, "", "  ")
	if err != nil {
		log.Printf("Failed to marshal metadata: %v", err)
		return ""
	}

	return string(metadataStr)
}

// sanitizeMetadata deep-copies metadata (via JSON round-trip, so the caller's
// map is never mutated), removes an exception message that duplicates the
// top-level log message, trims stack traces to the first few frames, and
// caps long string values.
func sanitizeMetadata(metadata map[string]interface{}, message string) map[string]interface{} {
	raw, err := json.Marshal(metadata)
	if err != nil {
		return metadata
	}

	var cleaned map[string]interface{}
	if err := json.Unmarshal(raw, &cleaned); err != nil {
		return metadata
	}

	if ctx, ok := cleaned["context"].(map[string]interface{}); ok {
		if exc, ok := ctx["exception"].(map[string]interface{}); ok {
			if excMsg, ok := exc["message"].(string); ok && message != "" &&
				(excMsg == message || strings.Contains(excMsg, message) || strings.Contains(message, excMsg)) {
				delete(exc, "message")
			}
			if trace, ok := exc["trace"].(string); ok {
				exc["trace"] = truncateStackTrace(trace, telegramMaxStackFrames)
			}
			if len(exc) == 0 {
				delete(ctx, "exception")
			}
		}
		if len(ctx) == 0 {
			delete(cleaned, "context")
		}
	}

	truncateStringValues(cleaned, telegramMaxFieldRunes)

	return cleaned
}

func truncateStackTrace(trace string, maxFrames int) string {
	lines := strings.Split(trace, "\n")
	if len(lines) <= maxFrames {
		return trace
	}
	return strings.Join(lines[:maxFrames], "\n") + fmt.Sprintf("\n… (%d more frames omitted)", len(lines)-maxFrames)
}

// truncateStringValues recursively caps long string values anywhere inside a
// decoded JSON value (maps/slices), in place.
func truncateStringValues(v interface{}, maxRunes int) {
	switch val := v.(type) {
	case map[string]interface{}:
		for k, child := range val {
			if s, ok := child.(string); ok {
				val[k] = truncateRunes(s, maxRunes)
			} else {
				truncateStringValues(child, maxRunes)
			}
		}
	case []interface{}:
		for i, child := range val {
			if s, ok := child.(string); ok {
				val[i] = truncateRunes(s, maxRunes)
			} else {
				truncateStringValues(child, maxRunes)
			}
		}
	}
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 0 {
		return ""
	}
	return string(runes[:maxRunes])
}

func truncateMetadataBlock(block string, maxRunes int) string {
	runes := []rune(block)
	if len(runes) <= maxRunes {
		return block
	}

	noticeRunes := []rune(telegramTruncationNotice)
	keep := maxRunes - len(noticeRunes)
	if keep <= 0 {
		return string(noticeRunes[:min(maxRunes, len(noticeRunes))])
	}
	return string(runes[:keep]) + telegramTruncationNotice
}

// telegramAPIResponse models the bits of Telegram's sendMessage response we
// care about for error handling and 429 backoff.
type telegramAPIResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

var parseErrorPattern = regexp.MustCompile(`(?i)can't parse entities|can't find end of|unsupported start tag`)

// sendTelegramMessage posts the message to Telegram, transparently retrying
// on HTTP 429 (honoring Telegram's retry_after) and, once, falling back to
// plain text if HTML parsing fails on the server side. It never logs the bot
// token or any URL containing it.
func (n *Notifier) sendTelegramMessage(botToken, chatID, text, parseMode string) error {
	plainTextRetried := false

	for attempt := 1; attempt <= telegramMaxSendAttempts; attempt++ {
		status, apiResp, err := n.postTelegramMessage(botToken, chatID, text, parseMode)
		if err != nil {
			return err
		}

		if status == http.StatusOK {
			return nil
		}

		if status == http.StatusTooManyRequests && attempt < telegramMaxSendAttempts {
			wait := time.Duration(apiResp.Parameters.RetryAfter) * time.Second
			if wait <= 0 {
				wait = time.Second
			}
			if wait > telegramMaxRetryWait {
				wait = telegramMaxRetryWait
			}
			log.Printf("Telegram rate limited (attempt %d/%d), retrying in %s", attempt, telegramMaxSendAttempts, wait)

			select {
			case <-time.After(wait):
				continue
			case <-n.ctx.Done():
				return fmt.Errorf("telegram delivery aborted during shutdown")
			}
		}

		if status == http.StatusBadRequest && !plainTextRetried && parseMode != "" && parseErrorPattern.MatchString(apiResp.Description) {
			plainTextRetried = true
			parseMode = ""
			text = stripHTMLTags(text)
			continue
		}

		log.Printf("Telegram API returned status %d: %s", status, apiResp.Description)
		return fmt.Errorf("telegram API error: status %d", status)
	}

	return fmt.Errorf("telegram API error: exceeded %d attempts", telegramMaxSendAttempts)
}

func (n *Notifier) postTelegramMessage(botToken, chatID, text, parseMode string) (int, telegramAPIResponse, error) {
	url := fmt.Sprintf("%s/bot%s/sendMessage", n.telegramBaseURL, botToken)
	payload := map[string]interface{}{
		"chat_id": chatID,
		"text":    text,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return 0, telegramAPIResponse{}, fmt.Errorf("failed to marshal Telegram payload: %w", err)
	}

	resp, err := n.client.Post(url, "application/json", bytes.NewBuffer(jsonData))
	if err != nil {
		return 0, telegramAPIResponse{}, fmt.Errorf("failed to send Telegram notification: %w", err)
	}
	defer resp.Body.Close()

	var apiResp telegramAPIResponse
	_ = json.NewDecoder(resp.Body).Decode(&apiResp)

	return resp.StatusCode, apiResp, nil
}

var htmlTagPattern = regexp.MustCompile(`<[^>]*>`)

// stripHTMLTags removes our own <b>/<pre> tags for the plain-text retry path.
// It does not need to unescape entities since the text was built from
// html.EscapeString'd fragments plus literal tags we inserted ourselves.
func stripHTMLTags(s string) string {
	return htmlTagPattern.ReplaceAllString(s, "")
}

// sendDiscord sends a notification to Discord (placeholder)
func (n *Notifier) sendDiscord(channel *models.Channel, logEntry *models.Log) {
	// TODO: Implement Discord webhook notification
	log.Printf("Discord notifications not yet implemented")
}

// sendPush sends a push notification (placeholder)
func (n *Notifier) sendPush(channel *models.Channel, logEntry *models.Log) {
	// TODO: Implement Web Push notification
	log.Printf("Push notifications not yet implemented")
}

// Helper functions

func meetsMinLevel(logLevel, minLevel models.LogLevel) bool {
	levels := map[models.LogLevel]int{
		models.LogLevelDebug:    0,
		models.LogLevelInfo:     1,
		models.LogLevelWarn:     2,
		models.LogLevelError:    3,
		models.LogLevelCritical: 4,
	}

	logLevelInt, ok1 := levels[logLevel]
	minLevelInt, ok2 := levels[minLevel]

	if !ok1 || !ok2 {
		return false
	}

	return logLevelInt >= minLevelInt
}

func getLogEmoji(level models.LogLevel) string {
	switch level {
	case models.LogLevelDebug:
		return "🔍"
	case models.LogLevelInfo:
		return "ℹ️"
	case models.LogLevelWarn:
		return "⚠️"
	case models.LogLevelError:
		return "❌"
	case models.LogLevelCritical:
		return "🚨"
	default:
		return "📝"
	}
}

// SetTelegramBaseURLForTesting overrides the Telegram API base URL (defaults
// to https://api.telegram.org). It exists so tests can point at an
// httptest.Server instead of the real Telegram API.
func (n *Notifier) SetTelegramBaseURLForTesting(baseURL string) {
	n.telegramBaseURL = baseURL
}

// SendTelegramForTesting exposes sendTelegram to black-box tests.
func (n *Notifier) SendTelegramForTesting(channel *models.Channel, logEntry *models.Log) {
	n.sendTelegram(channel, logEntry)
}

// SetBurstWindowForTesting overrides the burst-aggregation window (defaults
// to 60s) so tests don't have to wait a full minute for a window to flush.
func (n *Notifier) SetBurstWindowForTesting(d time.Duration) {
	n.burstWindow = d
}
