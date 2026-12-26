package service

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// Bound untrusted durations before multiplication. Codex weekly limits
// need a longer horizon than a transient overload.
func retryDeadline(now time.Time, seconds, epoch int64) time.Time {
	const maxSeconds = 8 * 24 * 3600
	if epoch > now.Unix() {
		seconds = max(seconds, epoch-now.Unix())
	}
	if seconds <= 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(min(seconds, maxSeconds)) * time.Second)
}

func ApplyRetryAdvice(err *types.NewAPIError, resp *http.Response, body []byte) {
	err.UpstreamStatus = resp.StatusCode
	now := time.Now()
	header := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if seconds, parseErr := strconv.ParseInt(header, 10, 64); parseErr == nil {
		err.RetryAt = retryDeadline(now, seconds, 0)
	} else if until, parseErr := http.ParseTime(header); parseErr == nil {
		err.RetryAt = retryDeadline(now, 0, until.Unix())
	}
	if len(body) == 0 {
		return
	}
	var payload struct {
		Error struct {
			ResetAt    int64 `json:"resets_at"`
			ResetIn    int64 `json:"resets_in_seconds"`
			RetryAfter int64 `json:"retry_after"`
		} `json:"error"`
	}
	if common.Unmarshal(body, &payload) == nil {
		advice := payload.Error
		until := retryDeadline(now, max(advice.ResetIn, advice.RetryAfter), advice.ResetAt)
		if until.After(err.RetryAt) {
			err.RetryAt = until
		}
	}
}

func upstreamCode(err *types.NewAPIError) string {
	code := strings.ToLower(string(err.GetErrorCode()))
	if code == "" || code == "unknown_error" {
		if detail, ok := err.RelayError.(types.OpenAIError); ok {
			return strings.ToLower(detail.Type)
		}
	}
	return code
}

// Recognize structured upstream errors only. A client message mentioning
// a quota, a local billing rejection, or a content block must never reroute.
func upstreamFailureStatus(err *types.NewAPIError) int {
	switch upstreamCode(err) {
	case "insufficient_quota", "usage_limit_reached", "quota_exceeded", "billing_hard_limit_reached", "rate_limit_exceeded", "rate_limit_error", "resource_exhausted":
		return http.StatusTooManyRequests
	case "server_error", "overloaded_error", "service_unavailable", "model_overloaded":
		return http.StatusServiceUnavailable
	case "invalid_request_error", "invalid_argument", "context_length_exceeded", "content_policy_violation", "content_filter", "invalid_prompt", "invalid_value", "unsupported_parameter", "insufficient_user_quota":
		return http.StatusBadRequest
	}
	if upstreamCodeIsModelDenial(err) {
		return http.StatusNotFound
	}
	if err.UpstreamStatus > 0 {
		return err.UpstreamStatus
	}
	return err.StatusCode
}

// Record the exclusion on the request as well as the short process-local
// pause. Even a slow fallback cannot revisit a key whose pause has expired.
func RecordRelayFailure(c *gin.Context, channel types.ChannelError, name string, err *types.NewAPIError) {
	if c == nil || channel.ChannelId <= 0 || (c.Request != nil && c.Request.Context().Err() != nil) || RelayErrorSource(err) == "local" {
		return
	}
	credential := model.RelayCredential(channel.ChannelId, common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl), channel.UsingKey)
	GetChannelConstraints(c).AddFilter(dto.ChannelFilter{Kind: dto.FilterFailedRelayKey, FailedRelayKey: credential})
	status := upstreamFailureStatus(err)
	switch {
	case status == http.StatusNotFound && upstreamCodeIsModelDenial(err):
		if channel.ChannelType == constant.ChannelTypeCodex {
			liveModels.reject(channel.ChannelId, channel.UsingKey, name, status, upstreamCode(err))
		}
	case status == 401 || status == 402 || status == 429:
		name = ""
	case status == 403:
		// A missing model permission says nothing about other models.
	case status == 408 || status >= 500 && status <= 599:
		name = ""
	default:
		return
	}
	until := err.RetryAt
	if !until.After(time.Now()) {
		interval := 10 * time.Second
		if status >= 400 && status < 500 && status != 408 {
			interval = time.Minute
		}
		until = time.Now().Add(interval)
	}
	model.PauseRelayKey(credential, name, until)
}

// Responses sometimes reports a refusal inside a successful HTTP transport.
// Map only recognized error codes; arbitrary clients' text is not evidence.
func ResponsesRefusal(detail types.OpenAIError, resp *http.Response, body []byte) *types.NewAPIError {
	err := types.WithOpenAIError(detail, resp.StatusCode)
	ApplyRetryAdvice(err, resp, body)
	status := upstreamFailureStatus(err)
	switch status {
	case http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		err.StatusCode = status
		return err
	}
	return nil
}

func upstreamCodeIsModelDenial(err *types.NewAPIError) bool {
	switch upstreamCode(err) {
	case "model_not_found", "model_not_supported", "unsupported_model", "model_access_denied", "model_not_available":
		return true
	}
	return false
}
