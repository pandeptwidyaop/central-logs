package worker_test

import (
	"central-logs/internal/config"
	"central-logs/internal/models"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"central-logs/internal/worker"
)

// captureLog redirects the standard logger's output into buf and returns a
// restore function. Tests that assert on log output must run sequentially
// (not t.Parallel) since the standard logger is process-global.
func captureLog(buf io.Writer) (restore func()) {
	log.SetOutput(buf)
	return func() { log.SetOutput(os.Stderr) }
}

func newTestNotifier(t *testing.T, baseURL string) *worker.Notifier {
	t.Helper()
	cfg := &config.Config{Telegram: config.TelegramConfig{BotToken: "test-token"}}
	n := worker.NewNotifier(nil, cfg)
	n.SetTelegramBaseURLForTesting(baseURL)
	return n
}

func testChannel() *models.Channel {
	return &models.Channel{
		ID:   "chan-1",
		Name: "test-channel",
		Type: models.ChannelTypeTelegram,
		Config: map[string]interface{}{
			"chat_id": "12345",
		},
	}
}

func testLog(message string) *models.Log {
	return &models.Log{
		ID:        "log-1",
		Level:     models.LogLevelError,
		Message:   message,
		Source:    "app/service",
		Timestamp: time.Now(),
	}
}

type capturedRequest struct {
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode"`
}

func TestSendTelegram_LongMessageTruncatedUnder4096(t *testing.T) {
	var captured []capturedRequest
	var mu sync.Mutex

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)
	logEntry := testLog("QueryException: SQLSTATE[HY000] huge query error")

	bigTrace := strings.Repeat("#0 /app/vendor/some/package/File.php(123): someFunction()\n", 200)
	logEntry.Metadata = map[string]interface{}{
		"context": map[string]interface{}{
			"exception": map[string]interface{}{
				"message": "QueryException: SQLSTATE[HY000] huge query error " + strings.Repeat("x", 4000),
				"trace":   bigTrace,
			},
		},
	}

	n.SendTelegramForTesting(testChannel(), logEntry)

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("expected 1 request, got %d", len(captured))
	}
	if n := utf8.RuneCountInString(captured[0].Text); n >= 4096 {
		t.Fatalf("expected text under 4096 runes, got %d", n)
	}
}

func TestSendTelegram_ExceptionMessageNotDuplicated(t *testing.T) {
	var captured capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)
	msg := "Something went wrong"
	logEntry := testLog(msg)
	logEntry.Metadata = map[string]interface{}{
		"context": map[string]interface{}{
			"exception": map[string]interface{}{
				"message": msg,
			},
		},
	}

	n.SendTelegramForTesting(testChannel(), logEntry)

	count := strings.Count(captured.Text, msg)
	if count != 1 {
		t.Fatalf("expected log message to appear exactly once, appeared %d times in: %s", count, captured.Text)
	}
}

func TestSendTelegram_HTMLEscaping(t *testing.T) {
	var captured capturedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)
	logEntry := testLog("<script>alert('x')</script> & co")
	logEntry.Source = "<svc>"

	n.SendTelegramForTesting(testChannel(), logEntry)

	if captured.ParseMode != "HTML" {
		t.Fatalf("expected parse_mode HTML, got %q", captured.ParseMode)
	}
	if strings.Contains(captured.Text, "<script>") || strings.Contains(captured.Text, "<svc>") {
		t.Fatalf("expected message/source to be HTML-escaped, got: %s", captured.Text)
	}
	if !strings.Contains(captured.Text, "&lt;script&gt;") {
		t.Fatalf("expected escaped message in text, got: %s", captured.Text)
	}
}

func TestSendTelegram_ParseErrorFallsBackToPlainText(t *testing.T) {
	var requests []capturedRequest
	var mu sync.Mutex

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		requests = append(requests, req)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: unsupported start tag"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)
	n.SendTelegramForTesting(testChannel(), testLog("plain message"))

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests (HTML then plain), got %d", len(requests))
	}
	if requests[0].ParseMode != "HTML" {
		t.Fatalf("expected first attempt to use HTML, got %q", requests[0].ParseMode)
	}
	if requests[1].ParseMode != "" {
		t.Fatalf("expected retry to drop parse_mode, got %q", requests[1].ParseMode)
	}
}

func TestSendTelegram_RetriesOn429ThenDelivers(t *testing.T) {
	var attempts int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)

	start := time.Now()
	n.SendTelegramForTesting(testChannel(), testLog("rate limited message"))
	elapsed := time.Since(start)

	if atomic.LoadInt32(&attempts) != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
	if elapsed < 1*time.Second {
		t.Fatalf("expected delivery to wait for retry_after, elapsed only %s", elapsed)
	}
}

func TestSendTelegram_BurstAggregation(t *testing.T) {
	var mu sync.Mutex
	var texts []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		texts = append(texts, req.Text)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)
	n.SetBurstWindowForTesting(50 * time.Millisecond)
	channel := testChannel()

	const burstCount = 5
	for i := 0; i < burstCount; i++ {
		n.SendTelegramForTesting(channel, testLog("recurring failure 42"))
	}

	mu.Lock()
	immediate := len(texts)
	mu.Unlock()
	if immediate != 1 {
		t.Fatalf("expected exactly 1 immediate message for a burst of %d duplicates, got %d", burstCount, immediate)
	}

	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		n := len(texts)
		mu.Unlock()
		if n >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("expected exactly 1 immediate + 1 summary message, got %d", n)
		case <-time.After(10 * time.Millisecond):
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(texts) != 2 {
		t.Fatalf("expected exactly 2 messages total (1 immediate + 1 summary), got %d", len(texts))
	}
	if !strings.Contains(texts[1], "×4 more occurrences") {
		t.Fatalf("expected summary to report 4 suppressed duplicates, got: %s", texts[1])
	}
}

func TestSendTelegram_NoTokenInLogs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Internal Server Error"}`))
	}))
	defer server.Close()

	n := newTestNotifier(t, server.URL)

	var logOutput strings.Builder
	restore := captureLog(&logOutput)
	defer restore()

	n.SendTelegramForTesting(testChannel(), testLog("boom"))

	if strings.Contains(logOutput.String(), "test-token") {
		t.Fatalf("log output must never contain the bot token: %s", logOutput.String())
	}
}
