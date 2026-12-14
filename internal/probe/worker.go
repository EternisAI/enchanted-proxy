package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/eternisai/enchanted-proxy/internal/config"
	"github.com/eternisai/enchanted-proxy/internal/logger"
	"github.com/eternisai/enchanted-proxy/internal/routing"
)

const (
	// A Responses API reply echoes the whole request config and runs past 4 KiB
	// even for a one-word answer.
	maxResponseBytes = 1 << 20
)

type probeWorker struct {
	service  *ProbeService
	ctx      context.Context // cancelled on shutdown to abort in-flight requests
	provider string          // provider name (for metrics labels and logging)
	model    string          // canonical model name (for metrics labels and logging)
	endpoint *routing.ProviderConfig
	probe    *routing.ProbeConfig
	client   *http.Client
	logger   *logger.Logger
	slack    *slackNotifier

	key      targetKey    // identity used to persist and restore this worker's state
	restored *targetState // state recovered from disk at startup; nil if none
}

// probeResult holds the outcome of a single probe execution.
type probeResult struct {
	success    bool
	statusCode int
	duration   time.Duration
	err        error // set on connection/read errors

	// Content match info (only meaningful on 2xx with expected response configured).
	contentMismatch bool
	expected        string
	got             string

	// Token usage (nil if not available or non-2xx).
	usage *probeTokenUsage

	// Error response body (on non-2xx, truncated).
	body string
}

// maxJitterFraction is the maximum jitter as a fraction of the probe interval,
// applied to the initial delay to spread out probe workers.
const maxJitterFraction = 0.25

// maxJitterDelay caps the absolute jitter so long intervals (e.g. 15m) don't
// cause workers to sit idle for minutes before the first probe.
const maxJitterDelay = 1 * time.Minute

func (w *probeWorker) run() {
	defer w.service.wg.Done()

	// Apply random initial jitter (up to 25% of interval, capped at 1 minute)
	// to spread out workers and avoid synchronized bursts.
	jitterBase := min(time.Duration(float64(w.probe.Interval)*maxJitterFraction), maxJitterDelay)
	var jitter time.Duration
	if jitterBase > 0 {
		jitter = time.Duration(rand.Int64N(int64(jitterBase)))
	}

	w.logger.Debug("started probe worker",
		slog.String("provider", w.provider),
		slog.String("model", w.model),
		slog.Duration("interval", w.probe.Interval),
		slog.Duration("retry_interval", w.probe.RetryInterval),
		slog.Duration("timeout", w.probe.Timeout),
		slog.Int("success_threshold", w.probe.SuccessThreshold),
		slog.Int("failure_threshold", w.probe.FailureThreshold),
		slog.Duration("initial_jitter", jitter),
		slog.Bool("resumed", w.restored != nil))

	healthy := false
	consecutiveCount := 0

	// probeNow makes the normal-operation loop probe without waiting for its
	// first tick, which is how a resumed worker whose interval already elapsed
	// gets checked right away.
	probeNow := false

	if w.restored != nil {
		// --- Resumed from persisted state ---
		// The initial stage exists to discover a state we do not know. Here we do
		// know it, and running the initial stage anyway would be actively harmful:
		// its first success is silent by design, so an endpoint that was failing
		// before the restart would recover without ever announcing it.
		healthy = w.resume(*w.restored)

		delay := w.resumeDelay(*w.restored, jitter)
		w.logger.Info("resuming probe from persisted state",
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.String("state", string(w.restored.State)),
			slog.Time("state_changed_at", w.restored.StateChangedAt),
			slog.Duration("first_probe_in", delay))

		select {
		case <-time.After(delay):
		case <-w.service.shutdown:
			return
		}
		probeNow = true
	} else {
		// Run the first probe after the jitter delay.
		select {
		case <-time.After(jitter):
		case <-w.service.shutdown:
			return
		}
	}

	// Each wait below is its own one-shot timer, started when the previous probe
	// returned, so the gap between two probes is always the full interval.
	//
	// A ticker measured wall-clock cadence instead, which a probe slower than its
	// own interval breaks: a slow endpoint with a long timeout legitimately runs
	// past the retry interval, and the tick that fell due mid-request is already
	// pending when the request returns, so the next probe starts immediately and
	// a failing provider is hit back to back for as long as it stays down. It
	// also made correctness depend on when the ticker was created relative to the
	// waits above it — a timer that does not exist until it is needed can leave
	// nothing pending.
	wait := w.probe.RetryInterval

	if w.restored == nil {
		// --- Stage 1: Initial ---
		// Use retry interval and accumulate consecutive results until one of the
		// thresholds is crossed. Only send a Slack notification if consecutive
		// failures reach the failure threshold; initial successes are silent.
		lastSuccess := false // tracks the previous result to detect outcome flips
		initial := true
		for initial {
			result := w.runProbe()
			if w.ctx.Err() != nil {
				break
			}
			w.service.state.RecordProbe(w.key, time.Now())

			// Reset counter on outcome flip.
			if result.success != lastSuccess {
				consecutiveCount = 0
				lastSuccess = result.success
			}
			consecutiveCount++

			if result.success {
				if consecutiveCount >= w.probe.SuccessThreshold {
					healthy = true
					consecutiveCount = 0
					w.logStateChange(result)
					initial = false
				} else {
					w.logProbeResult(result, consecutiveCount, w.probe.SuccessThreshold)
				}
			} else {
				if consecutiveCount >= w.probe.FailureThreshold {
					healthy = false
					consecutiveCount = 0
					w.logStateChange(result)
					w.sendSlackNotification(result)
					initial = false
				} else {
					w.logProbeResult(result, consecutiveCount, w.probe.FailureThreshold)
				}
			}

			if initial {
				select {
				case <-time.After(wait):
				case <-w.service.shutdown:
					return
				}
			}
		}
	}

	// --- Stage 2: Normal operation ---
	// Switch between healthy/failing states when the respective consecutive
	// threshold is met. Log every result, send Slack on state changes.
	if healthy {
		wait = w.probe.Interval
	} else {
		wait = w.probe.RetryInterval
	}

	for {
		if !probeNow {
			select {
			case <-time.After(wait):
			case <-w.service.shutdown:
				w.logger.Debug("stopped probe worker",
					slog.String("provider", w.provider),
					slog.String("model", w.model))
				return
			}
		}
		probeNow = false

		result := w.runProbe()
		if w.ctx.Err() != nil {
			continue
		}
		w.service.state.RecordProbe(w.key, time.Now())

		if healthy {
			if result.success {
				if consecutiveCount > 0 {
					// Had some failures before — restore normal interval.
					consecutiveCount = 0
					wait = w.probe.Interval
				}
				w.logProbeResult(result, consecutiveCount, w.probe.FailureThreshold)
			} else {
				consecutiveCount++
				if consecutiveCount == 1 {
					// First failure — switch to retry interval immediately
					// so we can quickly determine if this is a real outage.
					wait = w.probe.RetryInterval
				}
				if consecutiveCount >= w.probe.FailureThreshold {
					healthy = false
					consecutiveCount = 0
					w.logStateChange(result)
					w.sendSlackNotification(result)
				} else {
					w.logProbeResult(result, consecutiveCount, w.probe.FailureThreshold)
				}
			}
		} else {
			if result.success {
				consecutiveCount++
				if consecutiveCount >= w.probe.SuccessThreshold {
					healthy = true
					consecutiveCount = 0
					wait = w.probe.Interval
					w.logStateChange(result)
					w.sendSlackNotification(result)
				} else {
					w.logProbeResult(result, consecutiveCount, w.probe.SuccessThreshold)
				}
			} else {
				consecutiveCount = 0
				w.logProbeResult(result, consecutiveCount, w.probe.SuccessThreshold)
			}
		}
	}
}

// resume adopts a persisted state as the worker's current state and returns
// whether that state is healthy.
//
// The health gauge is published immediately so the metric reflects what is known
// from the moment the process starts, instead of reading as absent (and, for
// alerting rules, as a gap) until the first probe of the new process completes.
//
// No notification is sent: the transition into this state was announced by the
// process that recorded it.
func (w *probeWorker) resume(state targetState) bool {
	healthy := state.State == stateHealthy
	if healthy {
		probeHealthy.WithLabelValues(w.provider, w.model).Set(1)
	} else {
		probeHealthy.WithLabelValues(w.provider, w.model).Set(0)
	}
	return healthy
}

// resumeDelay returns how long a resumed worker should wait before its first
// probe: the unelapsed remainder of the interval that applies to its restored
// state, plus the usual jitter.
//
// Measuring from the last probe rather than from the state change is what keeps a
// crash-looping pod from re-probing every endpoint on every restart; the state
// change timestamp is the fallback for records written before a timestamp was
// ever flushed. Either way, an interval that has already elapsed yields a delay of
// just the jitter, so a long-down deployment is re-checked promptly.
func (w *probeWorker) resumeDelay(state targetState, jitter time.Duration) time.Duration {
	interval := w.probe.Interval
	if state.State != stateHealthy {
		interval = w.probe.RetryInterval
	}

	since := state.LastProbeAt
	if since.IsZero() {
		since = state.StateChangedAt
	}

	// Clamped to [0, interval]: a clock that moved backwards between processes
	// must not push the first probe further out than a full interval.
	remaining := min(max(interval-time.Since(since), 0), interval)

	return remaining + jitter
}

// logProbeResult logs an individual probe result that did not cause a state transition
// (i.e. the consecutive count is still below the threshold).
func (w *probeWorker) logProbeResult(result probeResult, consecutiveCount, threshold int) {
	if result.success {
		attrs := []any{
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.Int("count", consecutiveCount),
			slog.Int("threshold", threshold),
			slog.Int("status", result.statusCode),
			slog.Duration("duration", result.duration),
		}
		if result.usage != nil {
			attrs = append(attrs,
				slog.Int("prompt_tokens", result.usage.PromptTokens),
				slog.Int("completion_tokens", result.usage.CompletionTokens))
		}
		w.logger.Info("probe succeeded", attrs...)
	} else {
		attrs := []any{
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.Int("count", consecutiveCount),
			slog.Int("threshold", threshold),
		}
		if result.err != nil {
			attrs = append(attrs,
				slog.Duration("duration", result.duration),
				slog.String("error", result.err.Error()))
		} else {
			attrs = append(attrs,
				slog.Int("status", result.statusCode),
				slog.Duration("duration", result.duration),
				slog.String("body", result.body))
			if result.contentMismatch {
				attrs = append(attrs,
					slog.String("expected_content", result.expected),
					slog.String("actual_content", result.got))
			}
		}
		w.logger.Warn("probe failed", attrs...)
	}
}

// logStateChange logs a probe state transition (initial state, recovery, or new
// failure), updates the health gauge metric, and persists the new state so a
// restart resumes from it rather than rediscovering it.
func (w *probeWorker) logStateChange(result probeResult) {
	if result.success {
		probeHealthy.WithLabelValues(w.provider, w.model).Set(1)
	} else {
		probeHealthy.WithLabelValues(w.provider, w.model).Set(0)
	}

	w.service.state.RecordStateChange(w.key, healthStateFor(result.success), time.Now())

	if result.success {
		attrs := []any{
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.Int("status", result.statusCode),
			slog.Duration("duration", result.duration),
		}
		if result.usage != nil {
			attrs = append(attrs,
				slog.Int("prompt_tokens", result.usage.PromptTokens),
				slog.Int("completion_tokens", result.usage.CompletionTokens))
		}
		w.logger.Info("probe state changed to healthy", attrs...)
	} else {
		attrs := []any{
			slog.String("provider", w.provider),
			slog.String("model", w.model),
		}
		if result.err != nil {
			attrs = append(attrs,
				slog.Duration("duration", result.duration),
				slog.String("error", result.err.Error()))
		} else {
			attrs = append(attrs,
				slog.Int("status", result.statusCode),
				slog.Duration("duration", result.duration),
				slog.String("body", result.body))
			if result.contentMismatch {
				attrs = append(attrs,
					slog.String("expected_content", result.expected),
					slog.String("actual_content", result.got))
			}
		}
		w.logger.Warn("probe state changed to failing", attrs...)
	}
}

// sendSlackNotification sends a Slack notification for a probe state change, if configured.
func (w *probeWorker) sendSlackNotification(result probeResult) {
	if w.slack == nil {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	if err := w.slack.sendProbeNotification(ctx, w.provider, w.model, result); err != nil {
		w.logger.Warn("failed to send slack notification",
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.String("error", err.Error()))
	}
}

// runProbe executes a single probe request and returns the result.
// Only logs at Error level for programming errors (marshal/request creation failures).
// State-transition logging is handled by the caller (run method).
func (w *probeWorker) runProbe() probeResult {
	var reqBody map[string]any
	if w.endpoint.APIType == config.APITypeResponses {
		reqBody = buildResponsesProbeRequestBody(w.endpoint, w.probe)
	} else {
		reqBody = buildProbeRequestBody(w.endpoint, w.probe)
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		w.logger.Error("failed to marshal probe request",
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.String("error", err.Error()))
		return probeResult{err: err}
	}

	// A probe base URL replaces the endpoint's, which may exist only inside the
	// enclave.
	baseURL := w.endpoint.BaseURL
	if w.probe.BaseURL != "" {
		baseURL = w.probe.BaseURL
	}
	var url string
	if w.endpoint.APIType == config.APITypeResponses {
		url = strings.TrimRight(baseURL, "/") + "/responses"
	} else {
		url = strings.TrimRight(baseURL, "/") + "/chat/completions"
	}
	req, err := http.NewRequestWithContext(w.ctx, "POST", url, bytes.NewReader(bodyBytes))
	if err != nil {
		w.logger.Error("failed to create probe request",
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.String("error", err.Error()))
		return probeResult{err: err}
	}

	req.Header.Set("Content-Type", "application/json")
	if w.endpoint.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+w.endpoint.APIKey)
	}

	start := time.Now()
	resp, err := w.client.Do(req)
	duration := time.Since(start)

	if err != nil {
		// Don't record metrics for shutdown-induced cancellations.
		if w.ctx.Err() != nil {
			return probeResult{err: err}
		}
		w.logger.Debug("probe request failed",
			slog.String("provider", w.provider),
			slog.String("model", w.model),
			slog.Duration("duration", duration),
			slog.String("error", err.Error()))
		recordProbeResult(w.provider, w.model, 0, duration.Seconds(), false, false, nil)
		return probeResult{duration: duration, err: err}
	}
	defer resp.Body.Close()

	// Read response body (limited).
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		recordProbeResult(w.provider, w.model, resp.StatusCode, duration.Seconds(), false, false, nil)
		return probeResult{
			statusCode: resp.StatusCode,
			duration:   duration,
			err:        fmt.Errorf("reading response body: %w", err),
		}
	}

	// Parse the response to extract content and token usage.
	var parsed parsedResponse
	var parseErr error
	if w.endpoint.APIType == config.APITypeResponses {
		parsed, parseErr = parseResponsesAPIResponse(respBody)
	} else {
		parsed, parseErr = parseResponse(respBody)
	}
	if parseErr != nil {
		recordProbeResult(w.provider, w.model, resp.StatusCode, duration.Seconds(), false, false, nil)
		return probeResult{
			statusCode: resp.StatusCode,
			duration:   duration,
			err:        fmt.Errorf("parsing response body: %w", parseErr),
		}
	}

	// Check content match if configured and response was successful.
	// Content checking is only active when ExpectedResponse is non-nil AND non-empty.
	// Strip thinking tags (e.g. DeepSeek models wrap reasoning in <think>...</think>),
	// trim whitespace, then do a case-insensitive exact match.
	contentMatch := false
	hasExpectedResponse := w.probe.ExpectedResponse != nil && *w.probe.ExpectedResponse != ""

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && hasExpectedResponse {
		content := parsed.content
		if idx := strings.LastIndex(content, "</think>"); idx != -1 {
			content = content[idx+len("</think>"):]
		}
		contentMatch = strings.EqualFold(
			normalizeProbeContent(content),
			normalizeProbeContent(*w.probe.ExpectedResponse),
		)
	}

	recordProbeResult(w.provider, w.model, resp.StatusCode, duration.Seconds(), contentMatch, hasExpectedResponse, parsed.usage)

	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	if success && parsed.status != "" && parsed.status != "completed" {
		success = false
	}
	if success && hasExpectedResponse && !contentMatch {
		success = false
	}

	result := probeResult{
		success:    success,
		statusCode: resp.StatusCode,
		duration:   duration,
		usage:      parsed.usage,
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && hasExpectedResponse && !contentMatch {
		result.contentMismatch = true
		result.expected = *w.probe.ExpectedResponse
		result.got = truncate(parsed.content, 100)
	}

	if !success {
		result.body = truncate(string(respBody), 2048)
	}

	return result
}

// chatCompletionResponse is a minimal representation of the OpenAI chat completion response.
type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage,omitempty"`
}

// responsesAPIResponse is a minimal representation of an OpenAI Responses API response.
// See: https://platform.openai.com/docs/api-reference/responses
type responsesAPIResponse struct {
	Status string `json:"status"`
	Output []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
	Usage *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage,omitempty"`
}

// parsedResponse holds the extracted fields from a probe response (any API type).
type parsedResponse struct {
	content string
	status  string // Responses API status (e.g., "completed", "failed"); empty for chat completions.
	usage   *probeTokenUsage
}

// parseResponse extracts message content and token usage from a chat completion response body.
func parseResponse(body []byte) (parsedResponse, error) {
	var resp chatCompletionResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return parsedResponse{}, err
	}

	var result parsedResponse
	if len(resp.Choices) > 0 {
		result.content = resp.Choices[0].Message.Content
	}
	if resp.Usage != nil {
		result.usage = &probeTokenUsage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
		}
	}
	return result, nil
}

// parseResponsesAPIResponse extracts content, status, and token usage from a Responses API response.
// Content is concatenated from all output_text content blocks across all message outputs.
func parseResponsesAPIResponse(body []byte) (parsedResponse, error) {
	var resp responsesAPIResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return parsedResponse{}, err
	}

	var result parsedResponse
	result.status = resp.Status
	var contentParts []string
	for _, output := range resp.Output {
		if output.Type != "message" {
			continue
		}
		for _, content := range output.Content {
			if content.Type == "output_text" {
				contentParts = append(contentParts, content.Text)
			}
		}
	}
	result.content = strings.Join(contentParts, "")
	if resp.Usage != nil {
		result.usage = &probeTokenUsage{
			PromptTokens:     resp.Usage.InputTokens,
			CompletionTokens: resp.Usage.OutputTokens,
		}
	}
	return result, nil
}

// normalizeProbeContent prepares model output for case-insensitive comparison
// against ExpectedResponse. Some models reply with a trailing period (e.g. "OK."
// instead of "OK"), which is semantically correct but would otherwise fail an
// exact match — strip surrounding whitespace first, then any trailing dots.
func normalizeProbeContent(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), ".")
}

// truncate shortens a string to maxLen runes, appending "..." if truncated.
func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + fmt.Sprintf("... (%d bytes total)", len(s))
}
