package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/codex"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// Only management reads are subject to this cooldown. Never cache the
// successful payload, credentials or upstream body, even for other viewers.
type usageCooldown struct {
	status int
	until  time.Time
}

var usageCooldowns = struct {
	sync.Mutex
	entries map[[32]byte]usageCooldown
}{entries: make(map[[32]byte]usageCooldown)}

func pollCodexUsage(ctx context.Context, client *http.Client, baseURL string, key *codex.OAuthKey) (service.CodexUsageSnapshot, error) {
	id := sha256.Sum256([]byte(strings.TrimRight(baseURL, "/") + "\x00" + strings.TrimSpace(key.AccountID) + "\x00" + strings.TrimSpace(key.AccessToken)))
	now := time.Now()
	usageCooldowns.Lock()
	for k, pause := range usageCooldowns.entries {
		if !now.Before(pause.until) {
			delete(usageCooldowns.entries, k)
		}
	}
	pause, blocked := usageCooldowns.entries[id]
	usageCooldowns.Unlock()
	if blocked {
		return service.CodexUsageSnapshot{Status: pause.status, RetryAfter: int(math.Ceil(pause.until.Sub(now).Seconds()))}, nil
	}
	usage, err := service.ReadCodexUsage(ctx, client, baseURL, key.AccessToken, key.AccountID)
	if err == nil && (usage.Status == 401 || usage.Status == 403 || usage.Status == 429 || usage.RetryAfter > 0) {
		usage.RetryAfter = min(86400, max(60, usage.RetryAfter))
		usageCooldowns.Lock()
		usageCooldowns.entries[id] = usageCooldown{status: usage.Status, until: time.Now().Add(time.Duration(usage.RetryAfter) * time.Second)}
		usageCooldowns.Unlock()
	}
	return usage, err
}

func GetCodexChannelUsage(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ch, key := codexWhamChannel(c)
	if ch == nil {
		return
	}
	// Polling must not refresh a credential, write a channel, consume a
	// reset credit or echo an upstream error body to the management UI.
	var setting dto.ChannelSettings
	if ch.Setting != nil && *ch.Setting != "" && common.Unmarshal([]byte(*ch.Setting), &setting) != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "reason": "configuration"})
		return
	}
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "reason": "configuration"})
		return
	}
	baseURL := ch.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(constant.ChannelTypeCodex)
	}
	usage, err := pollCodexUsage(c.Request.Context(), client, baseURL, key)
	if err != nil || usage.Status != http.StatusOK {
		c.JSON(http.StatusOK, gin.H{"success": false, "upstream_status": usage.Status, "retry_after": usage.RetryAfter})
		return
	}
	var payload map[string]any
	if common.Unmarshal(usage.Body, &payload) != nil || payload["rate_limit"] == nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "reason": "unavailable"})
		return
	}
	if id, ok := payload["account_id"].(string); ok && id != "" && id != strings.TrimSpace(key.AccountID) {
		c.JSON(http.StatusOK, gin.H{"success": false, "reason": "credentials"})
		return
	}
	service.ObserveCodexQuota(ch, usage.Body)
	data := gin.H{}
	for _, field := range []string{"rate_limit", "additional_rate_limits", "rate_limit_reset_credits", "credits", "spend_control", "email", "user_id", "plan_type"} {
		if value, ok := payload[field]; ok {
			data[field] = value
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "upstream_status": usage.Status, "checked_at": usage.CheckedAt, "data": data})
}

func GetCodexChannelRateLimitResetCredits(c *gin.Context) {
	fetchCodexChannelWhamData(
		c,
		service.FetchCodexWhamRateLimitResetCredits,
		common.LogText("failed to fetch codex reset credits"),
		"Failed to fetch reset credit details. Please try again later",
	)
}

func ResetCodexChannelUsage(c *gin.Context) {
	fetchCodexChannelWhamData(
		c,
		service.ConsumeCodexWhamRateLimitResetCredit,
		common.LogText("failed to reset codex usage"),
		"Failed to reset usage. Please try again later",
	)
}

type codexWhamFetchFunc func(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	accessToken string,
	accountID string,
) (statusCode int, body []byte, err error)

func codexWhamChannel(c *gin.Context) (*model.Channel, *codex.OAuthKey) {
	channelId, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		common.ApiError(c, fmt.Errorf("invalid channel id: %w", err))
		return nil, nil
	}

	ch, err := model.GetChannelById(channelId, true)
	if err != nil {
		common.ApiError(c, err)
		return nil, nil
	}
	if ch == nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "channel not found"})
		return nil, nil
	}
	if ch.Type != constant.ChannelTypeCodex {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "channel type is not Codex"})
		return nil, nil
	}
	if ch.ChannelInfo.IsMultiKey {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "multi-key channel is not supported", "reason": "multi_key"})
		return nil, nil
	}

	oauthKey, err := codex.ParseOAuthKey(strings.TrimSpace(ch.Key))
	if err != nil {
		common.SysError(common.LogText("failed to parse oauth key: %s", err.Error()))
		c.JSON(http.StatusOK, gin.H{"success": false, "reason": "credentials", "message": "Failed to parse credentials. Please check the channel configuration"})
		return nil, nil
	}
	accessToken := strings.TrimSpace(oauthKey.AccessToken)
	accountID := strings.TrimSpace(oauthKey.AccountID)
	if accessToken == "" {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "codex channel: access_token is required", "reason": "credentials"})
		return nil, nil
	}
	if accountID == "" {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "codex channel: account_id is required", "reason": "credentials"})
		return nil, nil
	}
	return ch, oauthKey
}

func fetchCodexChannelWhamData(c *gin.Context, fetch codexWhamFetchFunc, logPrefix string, userMessage string) {
	ch, oauthKey := codexWhamChannel(c)
	if ch == nil {
		return
	}
	accessToken := strings.TrimSpace(oauthKey.AccessToken)
	accountID := strings.TrimSpace(oauthKey.AccountID)

	setting := ch.GetSetting()
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		common.ApiError(c, err)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	statusCode, body, err := fetch(ctx, client, ch.GetBaseURL(), accessToken, accountID)
	if err != nil {
		common.SysError(logPrefix + ": " + err.Error())
		common.ApiErrorT(c, userMessage)
		return
	}

	if (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden) && strings.TrimSpace(oauthKey.RefreshToken) != "" {
		refreshCtx, refreshCancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
		defer refreshCancel()

		res, refreshErr := service.RefreshCodexOAuthTokenWithProxy(refreshCtx, oauthKey.RefreshToken, setting.Proxy)
		if refreshErr == nil {
			oauthKey.AccessToken = res.AccessToken
			oauthKey.RefreshToken = res.RefreshToken
			oauthKey.LastRefresh = time.Now().Format(time.RFC3339)
			oauthKey.Expired = res.ExpiresAt.Format(time.RFC3339)
			if strings.TrimSpace(oauthKey.Type) == "" {
				oauthKey.Type = "codex"
			}

			encoded, encErr := common.Marshal(oauthKey)
			if encErr == nil {
				if model.DB.Model(&model.Channel{}).Where("id = ?", ch.Id).Update("key", string(encoded)).Error == nil {
					model.BumpSyncTopic(model.SyncTopicChannels)
				}
				model.InitChannelCache()
			}

			ctx2, cancel2 := context.WithTimeout(c.Request.Context(), 15*time.Second)
			defer cancel2()
			statusCode, body, err = fetch(ctx2, client, ch.GetBaseURL(), oauthKey.AccessToken, accountID)
			if err != nil {
				common.SysError(common.LogText("%s after refresh: %s", logPrefix, err.Error()))
				common.ApiErrorT(c, userMessage)
				return
			}
		}
	}

	ok := statusCode >= 200 && statusCode < 300
	if !ok {
		body = []byte(common.PublicErrorFieldsJSON(string(body)))
	}
	var payload any
	if common.Unmarshal(body, &payload) != nil {
		payload = string(body)
	}

	resp := gin.H{
		"success":         ok,
		"message":         "",
		"upstream_status": statusCode,
		"data":            payload,
	}
	if !ok {
		resp["message"] = fmt.Sprintf("upstream status: %d", statusCode)
	}
	c.JSON(http.StatusOK, resp)
}
