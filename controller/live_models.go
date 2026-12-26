package controller

import (
	"cmp"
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
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/advancedcustom"
	"github.com/QuantumNous/new-api/relay/channel/providerplugin"
	"github.com/QuantumNous/new-api/relay/channel/tencent"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
)

const upstreamModelPages = 100

// modelListPaging is how an upstream pages its model list. parse returns the
// ids of one page and the value of the cursor parameter for the next page,
// empty on the last one.
type modelListPaging struct {
	size   string // parameter asking for the largest page, if any
	cursor string
	parse  func(body []byte) (ids []string, next string, err error)
}

// ListUpstreamModels reads the complete model list of one key without changing
// anything stored. It serves the live catalog.
func ListUpstreamModels(ctx context.Context, ch *model.Channel, key string) (int, []service.LiveModel, error) {
	return listUpstreamModels(ctx, ch, key, true)
}

// listUpstreamModels is the one reader of upstream model lists. It uses the
// credentials, headers and proxy route the key's requests use. An incomplete
// list is an error, and a channel that has no list endpoint answers 404.
// Errors carry no credential. readOnly leaves an expired plugin credential to
// its own refresh task.
func listUpstreamModels(ctx context.Context, ch *model.Channel, key string, readOnly bool) (int, []service.LiveModel, error) {
	// The settings getters may persist repairs. Listing never writes.
	if ch.Setting != nil && *ch.Setting != "" && common.UnmarshalJsonStr(*ch.Setting, &dto.ChannelSettings{}) != nil ||
		ch.OtherSettings != "" && common.UnmarshalJsonStr(ch.OtherSettings, &dto.ChannelOtherSettings{}) != nil {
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
	if ch.Type == constant.ChannelTypeTaskPlugin {
		return listPluginModels(ctx, ch, key, &client, readOnly)
	}

	key = strings.TrimSpace(key)
	address, headers, err := modelListRequest(ch, key)
	if err != nil {
		return 0, nil, sanitizeFetchModelsError(err, key)
	}
	if address == "" {
		return http.StatusNotFound, nil, fmt.Errorf("channel does not configure a %s route", dto.AdvancedCustomModelListPath)
	}
	endpoint, err := url.Parse(address)
	if err != nil {
		return 0, nil, sanitizeFetchModelsError(err, key)
	}
	paging := modelListPagingOf(ch.Type)
	query := endpoint.Query()
	if paging.size != "" {
		query.Set(paging.size, "1000")
	}
	models := []service.LiveModel{}
	seen := map[string]bool{}
	cursor := ""
	for range upstreamModelPages {
		endpoint.RawQuery = query.Encode()
		status, body, err := getUpstreamModelPage(ctx, &client, endpoint.String(), headers)
		if err != nil {
			return status, nil, sanitizeAdvancedCustomRequestError(err, key, endpoint.String())
		}
		if status != http.StatusOK {
			if cursor != "" && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
				break // the endpoint exists, so this is a broken page of its list
			}
			return status, nil, nil
		}
		ids, next, err := paging.parse(body)
		if err != nil {
			return status, nil, err
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			models = append(models, service.LiveModel{ID: id, Listed: true})
		}
		if next == "" {
			return status, models, nil
		}
		if next == cursor {
			break // the cursor does not advance
		}
		cursor = next
		query.Set(paging.cursor, cursor)
	}
	return http.StatusOK, nil, errors.New("incomplete model list")
}

// modelListRequest is where a key's model list is read and with which headers.
// An empty address means that the channel has no list endpoint.
func modelListRequest(ch *model.Channel, key string) (address string, headers http.Header, err error) {
	baseURL := cmp.Or(ch.GetBaseURL(), constant.GetChannelBaseURL(ch.Type))
	plan := constant.ChannelSpecialBases[baseURL].OpenAIBaseURL
	switch ch.Type {
	case constant.ChannelTypeAdvancedCustom, constant.ChannelTypeVLLM, constant.ChannelTypeSGLang:
		settings := ch.GetOtherSettings()
		if _, ok := settings.AdvancedCustom.ModelListRoute(); !ok {
			return "", nil, nil
		}
		address, headers, err = (&advancedcustom.Adaptor{}).BuildModelListRequest(&relaycommon.RelayInfo{
			RelayFormat:    types.RelayFormatOpenAI,
			RelayMode:      relayconstant.RelayModeUnknown,
			RequestURLPath: dto.AdvancedCustomModelListPath,
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:          ch.Type,
				ChannelBaseUrl:       baseURL,
				ApiKey:               key,
				ChannelOtherSettings: settings,
			},
		})
		if err == nil {
			err = applyFetchModelsHeaderOverrides(ch, key, headers)
		}
		return address, headers, err
	case constant.ChannelTypeOllama:
		address = baseURL + "/api/tags"
	case constant.ChannelTypeGemini:
		address = baseURL + "/v1beta/models"
	case constant.ChannelTypeAli:
		address = baseURL + "/compatible-mode/v1/models"
	case constant.ChannelTypeZhipu_v4:
		address = cmp.Or(plan, baseURL+"/api/paas/v4") + "/models"
	case constant.ChannelTypeVolcEngine:
		// The OpenAI-compatible root is /api/v3; there is no /v1/models.
		address = baseURL + "/api/v3/models"
		if plan != "" {
			address = plan + "/v1/models"
		}
	case constant.ChannelTypeMoonshot:
		address = cmp.Or(plan, baseURL+"/v1") + "/models"
	case constant.ChannelTypeTencent:
		if strings.Contains(key, "|") {
			return "", nil, nil // signed requests go to an API without a list
		}
		if baseURL == constant.GetChannelBaseURL(ch.Type) {
			baseURL = tencent.TokenHubBaseURL
		}
		address = baseURL + "/v1/models"
	default:
		address = relaycommon.GetFullRequestURL(baseURL, "/v1/models", ch.Type)
	}
	headers, err = buildFetchModelsHeaders(ch, key)
	return address, headers, err
}

func modelListPagingOf(channelType int) modelListPaging {
	switch channelType {
	case constant.ChannelTypeAnthropic:
		return modelListPaging{size: "limit", cursor: "after_id", parse: parseModelIDPage}
	case constant.ChannelTypeGemini:
		return modelListPaging{size: "pageSize", cursor: "pageToken", parse: parseModelNamePage}
	case constant.ChannelTypeCohere:
		return modelListPaging{size: "page_size", cursor: "page_token", parse: parseModelNamePage}
	case constant.ChannelTypeOllama:
		return modelListPaging{parse: parseModelNamePage}
	default:
		return modelListPaging{cursor: "after", parse: parseModelIDPage}
	}
}

func getUpstreamModelPage(ctx context.Context, client *http.Client, address string, headers http.Header) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, nil, err
	}
	request.Header = headers.Clone()
	if host := headers.Get("Host"); host != "" {
		request.Host = host
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	return response.StatusCode, body, err
}

// parseModelIDPage reads a page in the OpenAI and Anthropic format.
func parseModelIDPage(body []byte) (ids []string, next string, err error) {
	type item struct {
		ID string `json:"id"`
	}
	var page struct {
		Data    *[]item `json:"data"`
		HasMore bool    `json:"has_more"`
	}
	if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
		page.Data = &[]item{} // some compatible servers send the bare array
		err = common.Unmarshal(body, page.Data)
	} else {
		err = common.Unmarshal(body, &page)
	}
	if err != nil {
		return nil, "", fmt.Errorf("invalid OpenAI Models response: %w", err)
	}
	if page.Data == nil {
		return nil, "", errors.New("invalid OpenAI Models response: data is required")
	}
	names := make([]string, 0, len(*page.Data))
	for _, entry := range *page.Data {
		names = append(names, entry.ID)
	}
	if ids, err = validModelIDs(names); err != nil {
		return nil, "", err
	}
	if page.HasMore {
		if len(ids) == 0 {
			return nil, "", errors.New("incomplete model list")
		}
		next = ids[len(ids)-1]
	}
	return ids, next, nil
}

// parseModelNamePage reads a page of the Gemini, Cohere and Ollama lists.
func parseModelNamePage(body []byte) (ids []string, next string, err error) {
	var page struct {
		Models *[]struct {
			Name string `json:"name"`
		} `json:"models"`
		GeminiToken string `json:"nextPageToken"`
		CohereToken string `json:"next_page_token"`
	}
	if err = common.Unmarshal(body, &page); err != nil {
		return nil, "", fmt.Errorf("invalid model list: %w", err)
	}
	if page.Models == nil {
		return nil, "", errors.New("invalid model list: models is required")
	}
	names := make([]string, 0, len(*page.Models))
	for _, entry := range *page.Models {
		names = append(names, strings.TrimPrefix(strings.TrimSpace(entry.Name), "models/"))
	}
	ids, err = validModelIDs(names)
	return ids, cmp.Or(page.GeminiToken, page.CohereToken), err
}

// validModelIDs drops entries nobody could call. A page of nothing else is not
// understood, unlike an empty one.
func validModelIDs(names []string) ([]string, error) {
	ids := normalizeModelNames(names)
	if len(names) > 0 && len(ids) == 0 {
		return nil, errors.New("OpenAI Models response contains no valid model IDs")
	}
	return ids, nil
}

// listPluginModels reads the list of a task plugin channel through its
// plugin's /v1/models relay route.
func listPluginModels(ctx context.Context, ch *model.Channel, key string, client *http.Client, readOnly bool) (int, []service.LiveModel, error) {
	plugin, ok := service.PluginOfChannel(ch)
	if !ok {
		return 0, nil, errors.New("task plugin is not registered")
	}
	settings := ch.GetOtherSettings()
	settings.AdvancedCustom = plugin.Meta.ChannelRelayConfig(plugin.ChannelConfigFor(settings.PluginConfig), settings.PluginRoutes)
	if _, ok := settings.AdvancedCustom.ModelListRoute(); !ok {
		return http.StatusNotFound, nil, fmt.Errorf("plugin %s has no %s relay route", plugin.Meta.Key, dto.AdvancedCustomModelListPath)
	}
	credential, stored := jsplugin.ParseCredential(key)
	if stored && credential.NeedsLogin || strings.TrimSpace(key) == "" && service.ChannelSupportsPluginLogin(ch) {
		return http.StatusUnauthorized, nil, service.ErrPluginCredentialNeedsLogin
	}
	info := &relaycommon.RelayInfo{
		RelayFormat:    types.RelayFormatOpenAI,
		RelayMode:      relayconstant.RelayModeUnknown,
		RequestURLPath: dto.AdvancedCustomModelListPath,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          ch.Type,
			ChannelId:            ch.Id,
			ChannelIsMultiKey:    ch.ChannelInfo.IsMultiKey,
			ChannelMultiKeyIndex: pluginKeyIndex(ch, key),
			ChannelBaseUrl:       ch.GetBaseURL(),
			ApiKey:               key,
			ChannelSetting:       ch.SettingForKey(key),
			ChannelOtherSettings: settings,
		},
	}
	requests, answered := 0, 0
	body, err := providerplugin.FetchModelList(ctx, plugin, info, providerplugin.ManagementClient{
		Override: func(headers http.Header, apiKey string) error {
			return applyFetchModelsHeaderOverrides(ch, apiKey, headers)
		},
		Send: func(request *http.Request) (*http.Response, error) {
			requests++
			response, err := client.Do(request)
			if err == nil {
				answered = response.StatusCode
			}
			return response, err
		},
		ReadOnly: readOnly,
	})
	if err != nil {
		status := 0
		if refusal, ok := errors.AsType[*providerplugin.StatusError](err); ok {
			status = refusal.Status
		} else if refusal, ok := errors.AsType[*jsplugin.UpstreamError](err); ok {
			status = refusal.Status // the plugin may leave it to the HTTP status
			if status == 0 && answered != http.StatusOK {
				status = answered
			}
		}
		if requests > 1 && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
			status = 0 // a broken page of an existing list
		}
		return status, nil, sanitizeFetchModelsError(err, key)
	}
	ids, next, err := parseModelIDPage(body)
	if err == nil && next != "" {
		err = errors.New("incomplete model list")
	}
	if err != nil {
		return http.StatusOK, nil, err
	}
	models := make([]service.LiveModel, 0, len(ids))
	for _, id := range ids {
		models = append(models, service.LiveModel{ID: id, Listed: true})
	}
	return http.StatusOK, models, nil
}
