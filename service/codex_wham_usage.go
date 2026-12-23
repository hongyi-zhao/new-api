package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

type CodexUsageSnapshot struct {
	Status     int
	CheckedAt  int64
	RetryAfter int
	Body       []byte
}

var codexUsageReads singleflight.Group

// Only the verified account's general rate limit applies to every model.
// Omitted/partial data, add-on buckets and reset credits are not proof of
// available capacity. Use the later reset when both windows are exhausted.
func ObserveCodexQuota(channel *model.Channel, body []byte) {
	type window struct {
		Used       *float64 `json:"used_percent"`
		ResetAt    int64    `json:"reset_at"`
		ResetAfter int64    `json:"reset_after_seconds"`
	}
	var usage struct {
		Plan  string `json:"plan_type"`
		Limit struct {
			Allowed   *bool  `json:"allowed"`
			Reached   *bool  `json:"limit_reached"`
			Primary   window `json:"primary_window"`
			Secondary window `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if common.Unmarshal(body, &usage) != nil {
		return
	}
	limit := usage.Limit
	now := time.Now()
	var until time.Time
	var windows []model.QuotaWindow
	blocked := limit.Allowed != nil && !*limit.Allowed || limit.Reached != nil && *limit.Reached
	for _, w := range []window{limit.Primary, limit.Secondary} {
		if w.Used != nil && *w.Used >= 0 && *w.Used <= 100 {
			reset := w.ResetAt
			if reset == 0 && w.ResetAfter > 0 {
				reset = now.Unix() + w.ResetAfter
			}
			windows = append(windows, model.QuotaWindow{Remaining: 100 - *w.Used, ResetAt: reset})
		}
		if w.Used != nil && *w.Used >= 100 {
			blocked = true
			if reset := retryDeadline(now, w.ResetAfter, w.ResetAt); reset.After(until) {
				until = reset
			}
		}
	}
	if blocked && until.IsZero() {
		until = now.Add(time.Minute)
	}
	model.ObserveChannelUsage(channel, usage.Plan, windows)
	if blocked || limit.Allowed != nil || limit.Reached != nil ||
		(limit.Primary.Used != nil && limit.Secondary.Used != nil) {
		model.ObserveRelayQuota(channel, until)
	}
}

func FetchCodexWhamUsage(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	accessToken string,
	accountID string,
) (statusCode int, body []byte, err error) {
	result, err := ReadCodexUsage(ctx, client, baseURL, accessToken, accountID)
	return result.Status, result.Body, err
}

// The account page and model discovery may need the same read simultaneously.
// Coalesce only in-flight GETs with identical upstream, transport and credentials.
func ReadCodexUsage(ctx context.Context, client *http.Client, baseURL, accessToken, accountID string) (CodexUsageSnapshot, error) {
	if client == nil {
		return CodexUsageSnapshot{}, fmt.Errorf("nil http client")
	}
	bu := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	at := strings.TrimSpace(accessToken)
	aid := strings.TrimSpace(accountID)
	if bu == "" || at == "" || aid == "" {
		return CodexUsageSnapshot{}, fmt.Errorf("missing Codex usage configuration")
	}
	key := fmt.Sprintf("%p:%x", client.Transport, sha256.Sum256([]byte(bu+"\x00"+aid+"\x00"+at)))
	read := codexUsageReads.DoChan(key, func() (any, error) {
		// A disconnected viewer must not cancel another subscriber's read.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(readCtx, http.MethodGet, bu+"/backend-api/wham/usage", nil)
		if err != nil {
			return CodexUsageSnapshot{}, err
		}
		setCodexWhamRequestHeaders(req, at, aid)
		direct := *client
		direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := direct.Do(req)
		if err != nil {
			return CodexUsageSnapshot{}, err
		}
		defer resp.Body.Close()
		result := CodexUsageSnapshot{Status: resp.StatusCode}
		if resp.StatusCode != http.StatusOK {
			retry := resp.Header.Get("Retry-After")
			if seconds, err := strconv.Atoi(retry); err == nil {
				result.RetryAfter = max(0, seconds)
			} else if until, err := http.ParseTime(retry); err == nil {
				result.RetryAfter = max(0, int(time.Until(until).Seconds())+1)
			}
			return result, nil
		}
		result.Body, err = io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		result.CheckedAt = time.Now().Unix()
		return result, err
	})
	select {
	case <-ctx.Done():
		return CodexUsageSnapshot{}, ctx.Err()
	case value := <-read:
		result, _ := value.Val.(CodexUsageSnapshot)
		return result, value.Err
	}
}

func FetchCodexWhamRateLimitResetCredits(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	accessToken string,
	accountID string,
) (statusCode int, body []byte, err error) {
	if client == nil {
		return 0, nil, fmt.Errorf("nil http client")
	}
	bu := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if bu == "" {
		return 0, nil, fmt.Errorf("empty baseURL")
	}
	at := strings.TrimSpace(accessToken)
	aid := strings.TrimSpace(accountID)
	if at == "" {
		return 0, nil, fmt.Errorf("empty accessToken")
	}
	if aid == "" {
		return 0, nil, fmt.Errorf("empty accountID")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bu+"/backend-api/wham/rate-limit-reset-credits", nil)
	if err != nil {
		return 0, nil, err
	}
	setCodexWhamRequestHeaders(req, at, aid)

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func ConsumeCodexWhamRateLimitResetCredit(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	accessToken string,
	accountID string,
) (statusCode int, body []byte, err error) {
	if client == nil {
		return 0, nil, fmt.Errorf("nil http client")
	}
	bu := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if bu == "" {
		return 0, nil, fmt.Errorf("empty baseURL")
	}
	at := strings.TrimSpace(accessToken)
	aid := strings.TrimSpace(accountID)
	if at == "" {
		return 0, nil, fmt.Errorf("empty accessToken")
	}
	if aid == "" {
		return 0, nil, fmt.Errorf("empty accountID")
	}

	requestBody, err := common.Marshal(map[string]string{
		"redeem_request_id": uuid.NewString(),
	})
	if err != nil {
		return 0, nil, err
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		bu+"/backend-api/wham/rate-limit-reset-credits/consume",
		bytes.NewReader(requestBody),
	)
	if err != nil {
		return 0, nil, err
	}
	setCodexWhamRequestHeaders(req, at, aid)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func setCodexWhamRequestHeaders(req *http.Request, accessToken string, accountID string) {
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("chatgpt-account-id", accountID)
	req.Header.Set("Accept", "application/json")
	if req.Header.Get("originator") == "" {
		req.Header.Set("originator", "codex_cli_rs")
	}
}
