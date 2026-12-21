package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

const (
	codexLatestReleaseURL      = "https://api.github.com/repos/openai/codex/releases/latest"
	codexClientVersionCacheTTL = time.Hour
)

type codexClientVersionCache struct {
	sync.Mutex
	version   string
	expiresAt time.Time
}

var latestCodexClientVersion codexClientVersionCache

func GetLatestCodexClientVersion(ctx context.Context, client *http.Client) (string, error) {
	if version := strings.TrimSpace(os.Getenv("CODEX_CLIENT_VERSION")); version != "" {
		return version, nil
	}
	return latestCodexClientVersion.get(ctx, client, codexLatestReleaseURL, time.Now())
}

func (cache *codexClientVersionCache) get(ctx context.Context, client *http.Client, releaseURL string, now time.Time) (string, error) {
	cache.Lock()
	defer cache.Unlock()

	if cache.version != "" && now.Before(cache.expiresAt) {
		return cache.version, nil
	}

	version, err := fetchLatestCodexClientVersion(ctx, client, releaseURL)
	if err != nil {
		if cache.version != "" {
			cache.expiresAt = now.Add(codexClientVersionCacheTTL)
			return cache.version, nil
		}
		return "", err
	}

	cache.version = version
	cache.expiresAt = now.Add(codexClientVersionCacheTTL)
	return version, nil
}

func fetchLatestCodexClientVersion(ctx context.Context, client *http.Client, releaseURL string) (string, error) {
	if client == nil {
		return "", fmt.Errorf("nil http client")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "new-api")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("codex release lookup failed: status=%d", resp.StatusCode)
	}

	var release struct {
		Name       string `json:"name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := common.DecodeJson(resp.Body, &release); err != nil {
		return "", err
	}
	if release.Draft || release.Prerelease {
		return "", fmt.Errorf("latest codex release is not stable")
	}
	version := strings.TrimSpace(release.Name)
	if version == "" {
		return "", fmt.Errorf("latest codex release has no version name")
	}
	return version, nil
}

func FetchCodexModels(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	oauthKey *CodexOAuthKey,
	clientVersion string,
) (statusCode int, models []string, err error) {
	status, catalog, err := fetchCodexCatalog(ctx, client, baseURL, oauthKey, clientVersion, nil)
	for _, item := range catalog {
		models = append(models, item.Slug)
	}
	return status, models, err
}

type codexModel struct {
	Slug       string   `json:"slug"`
	Plans      []string `json:"available_in_plans"`
	Supported  *bool    `json:"supported_in_api"`
	Visibility string   `json:"visibility"`
}

func fetchCodexCatalog(ctx context.Context, client *http.Client, baseURL string, oauthKey *CodexOAuthKey, clientVersion string, channel *model.Channel) (statusCode int, models []codexModel, err error) {
	if client == nil {
		return 0, nil, fmt.Errorf("nil http client")
	}
	if oauthKey == nil {
		return 0, nil, fmt.Errorf("nil oauth key")
	}

	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	accessToken := strings.TrimSpace(oauthKey.AccessToken)
	accountID := strings.TrimSpace(oauthKey.AccountID)
	clientVersion = strings.TrimSpace(clientVersion)
	if baseURL == "" {
		return 0, nil, fmt.Errorf("empty baseURL")
	}
	if accessToken == "" {
		return 0, nil, fmt.Errorf("codex channel: access_token is required")
	}
	if accountID == "" {
		return 0, nil, fmt.Errorf("codex channel: account_id is required")
	}
	if clientVersion == "" {
		return 0, nil, fmt.Errorf("codex channel: client_version is required")
	}

	modelsURL, err := url.Parse(baseURL + "/backend-api/codex/models")
	if err != nil {
		return 0, nil, err
	}
	query := modelsURL.Query()
	query.Set("client_version", clientVersion)
	modelsURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("ChatGPT-Account-Id", accountID)
	req.Header.Set("User-Agent", "codex-cli/"+clientVersion)
	req.Header.Set("originator", "codex_cli_rs")
	req.Header.Set("Accept", "application/json")

	// Do not forward the account header or bearer token across a redirect.
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, nil
	}

	var result struct {
		Models []codexModel `json:"models"`
	}
	if err := common.Unmarshal(body, &result); err != nil {
		return resp.StatusCode, nil, err
	}

	if result.Models == nil {
		return resp.StatusCode, nil, fmt.Errorf("missing Codex models")
	}
	var usage struct {
		Plan      string `json:"plan_type"`
		AccountID string `json:"account_id"`
	}
	needsPlan := slices.ContainsFunc(result.Models, func(m codexModel) bool { return m.Plans != nil })
	if needsPlan || channel != nil {
		status, body, err := FetchCodexWhamUsage(ctx, &direct, baseURL, accessToken, accountID)
		valid := err == nil && status == http.StatusOK
		if !valid && (needsPlan || status == http.StatusUnauthorized || status == http.StatusForbidden) {
			return status, nil, err
		}
		valid = valid && common.Unmarshal(body, &usage) == nil
		if needsPlan && (!valid || strings.TrimSpace(usage.Plan) == "") {
			return status, nil, fmt.Errorf("missing Codex subscription plan")
		}
		if usage.AccountID != "" && usage.AccountID != accountID {
			return http.StatusForbidden, nil, fmt.Errorf("Codex account mismatch")
		}
		if channel != nil && valid {
			ObserveCodexQuota(channel, body)
		}
	}
	seen := make(map[string]struct{}, len(result.Models))
	for _, item := range result.Models {
		slug := strings.TrimSpace(item.Slug)
		if slug == "" {
			return resp.StatusCode, nil, fmt.Errorf("empty Codex model slug")
		}
		if item.Supported != nil && !*item.Supported {
			continue
		}
		if item.Plans != nil && !slices.ContainsFunc(item.Plans, func(plan string) bool {
			return strings.EqualFold(strings.TrimSpace(plan), strings.TrimSpace(usage.Plan))
		}) {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		item.Slug = slug
		models = append(models, item)
	}
	return resp.StatusCode, models, nil
}
