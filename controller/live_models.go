package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

const upstreamModelPages = 100

// ListUpstreamModels reads every page of GET /v1/models for one key of an
// Anthropic or OpenAI(-compatible) channel, with the credentials, headers and
// proxy route its requests use. An incomplete list is an error.
func ListUpstreamModels(ctx context.Context, ch *model.Channel, key string) (int, []service.LiveModel, error) {
	key = strings.TrimSpace(key)
	headers, err := buildFetchModelsHeaders(ch, key)
	if err != nil {
		return 0, nil, err
	}
	// GetSetting may persist repairs. Listing is strictly read-only.
	if ch.Setting != nil && *ch.Setting != "" && common.UnmarshalJsonStr(*ch.Setting, &dto.ChannelSettings{}) != nil {
		return 0, nil, errors.New("malformed channel settings")
	}
	setting := ch.SettingForKey(key)
	shared, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return 0, nil, err
	}
	// Do not forward the credential across a redirect.
	client := *shared
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	baseURL := ch.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(ch.Type)
	}
	endpoint, err := url.Parse(relaycommon.GetFullRequestURL(baseURL, "/v1/models", ch.Type))
	if err != nil {
		return 0, nil, err
	}
	query, cursor := endpoint.Query(), "after"
	if ch.Type == constant.ChannelTypeAnthropic {
		query.Set("limit", "1000")
		cursor = "after_id"
	}

	models := []service.LiveModel{}
	seen := map[string]bool{}
	for page := range upstreamModelPages {
		endpoint.RawQuery = query.Encode()
		status, items, more, err := fetchUpstreamModelPage(ctx, &client, endpoint.String(), headers)
		if err != nil || status != http.StatusOK {
			if page > 0 && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
				// The endpoint exists, so this is a broken page of its list.
				return http.StatusOK, nil, errors.New("incomplete model list")
			}
			return status, nil, err
		}
		known := len(models)
		for _, id := range items {
			if !seen[id] {
				seen[id] = true
				models = append(models, service.LiveModel{ID: id, Listed: true})
			}
		}
		if !more {
			return status, models, nil
		}
		if len(models) == known {
			break // the cursor does not advance
		}
		query.Set(cursor, items[len(items)-1])
	}
	return http.StatusOK, nil, errors.New("incomplete model list")
}

func fetchUpstreamModelPage(ctx context.Context, client *http.Client, endpoint string, headers http.Header) (status int, ids []string, more bool, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, false, err
	}
	request.Header = headers.Clone()
	if host := headers.Get("Host"); host != "" {
		request.Host = host
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, nil, false, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return response.StatusCode, nil, false, err
	}

	type item struct {
		ID string `json:"id"`
	}
	var result struct {
		Data    *[]item `json:"data"`
		HasMore bool    `json:"has_more"`
	}
	if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
		result.Data = &[]item{} // some compatible servers send the bare array
		err = common.Unmarshal(body, result.Data)
	} else {
		err = common.Unmarshal(body, &result)
	}
	if err == nil && result.Data == nil {
		err = errors.New("data is required")
	}
	if err != nil {
		return response.StatusCode, nil, false, fmt.Errorf("invalid model list: %w", err)
	}
	for _, entry := range *result.Data {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			return response.StatusCode, nil, false, errors.New("invalid model list: empty model id")
		}
		ids = append(ids, id)
	}
	return response.StatusCode, ids, result.HasMore, nil
}
