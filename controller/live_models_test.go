package controller

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	routedto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretKey = "sk-ant-secret"

// useLiveUpstream installs a catalog over a fake upstream. Whatever a test
// does, only model lists are requested and no key reaches the log.
func useLiveUpstream(t *testing.T, answer http.HandlerFunc) (*service.LiveModelCatalog, string) {
	t.Helper()
	return useLiveUpstreamAt(t, "/v1/models", answer)
}

func useLiveUpstreamAt(t *testing.T, path string, answer http.HandlerFunc) (*service.LiveModelCatalog, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, path, r.URL.Path)
		answer(w, r)
	}))
	catalog := service.NewLiveModelCatalog(ListUpstreamModels)
	oldModels, oldCache := model.LiveModels, common.MemoryCacheEnabled
	model.LiveModels = catalog
	// A file, as in production, takes the writes of concurrent fetches.
	logged, err := os.Create(filepath.Join(t.TempDir(), "log"))
	require.NoError(t, err)
	common.LogWriterMu.Lock()
	oldOut, oldErr := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = logged, logged
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		server.Close()
		model.LiveModels, common.MemoryCacheEnabled = oldModels, oldCache
		model.InvalidatePricingCache()
		common.LogWriterMu.Lock()
		gin.DefaultWriter, gin.DefaultErrorWriter = oldOut, oldErr
		common.LogWriterMu.Unlock()
		text, err := os.ReadFile(logged.Name())
		assert.NoError(t, err)
		assert.NoError(t, logged.Close())
		assert.NotContains(t, string(text), "sk-ant")
	})
	return catalog, server.URL
}

func createLiveChannel(t *testing.T, ch *model.Channel) *model.Channel {
	t.Helper()
	ch.Status, ch.Group = common.ChannelStatusEnabled, "default"
	ch.Key = cmp.Or(ch.Key, secretKey)
	require.NoError(t, model.DB.Create(ch).Error)
	require.NoError(t, ch.AddAbilities(nil))
	return ch
}

func requestModelList(t *testing.T, handler func(*gin.Context, int), channelType int, name string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Params = gin.Params{{Key: "model", Value: name}}
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	handler(ctx, channelType)
	return recorder
}

func selectionStatus(name string, pinned int) (channelID, status int) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	if pinned != 0 {
		service.GetChannelConstraints(ctx).AddPin(routedto.ChannelPin{ChannelId: pinned, Source: routedto.PinSourceToken, Rank: routedto.PinRankToken, RetryMode: routedto.PinRetrySingleAttempt})
	}
	ch, _, err := service.SelectChannelForRequest(ctx, name, &service.RetryParam{Ctx: ctx, TokenGroup: "default", ModelName: name})
	if err != nil {
		return 0, err.StatusCode
	}
	return ch.Id, http.StatusOK
}

func TestCodexCatalogParityReadsEveryPage(t *testing.T) {
	setupModelListControllerTestDB(t)
	var answer atomic.Value
	_, baseURL := useLiveUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		answer.Load().(func(http.ResponseWriter, *http.Request))(w, r)
	})
	cursors := map[int]string{constant.ChannelTypeAnthropic: "after_id", constant.ChannelTypeOpenAI: "after"}
	for channelType, cursor := range cursors {
		ch := &model.Channel{Type: channelType, BaseURL: &baseURL, OpenAIOrganization: new("org-1")}
		list := func(respond func(http.ResponseWriter, *http.Request)) (int, []service.LiveModel, error) {
			answer.Store(respond)
			return ListUpstreamModels(context.Background(), ch, secretKey)
		}
		status, models, err := list(func(w http.ResponseWriter, r *http.Request) {
			if channelType == constant.ChannelTypeAnthropic {
				assert.Equal(t, secretKey, r.Header.Get("x-api-key"))
				assert.Equal(t, "1000", r.URL.Query().Get("limit"))
				assert.NotEmpty(t, r.Header.Get("anthropic-version"))
			} else {
				assert.Equal(t, "Bearer "+secretKey, r.Header.Get("Authorization"))
				assert.Equal(t, "org-1", r.Header.Get("OpenAI-Organization"))
			}
			switch r.URL.Query().Get(cursor) {
			case "":
				fmt.Fprint(w, `{"data":[{"id":"m1"},{"id":"m2"}],"has_more":true,"last_id":"m2"}`)
			case "m2":
				fmt.Fprint(w, `{"data":[{"id":"m3"}],"has_more":false}`)
			}
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, []service.LiveModel{{ID: "m1", Listed: true}, {ID: "m2", Listed: true}, {ID: "m3", Listed: true}}, models)

		for name, tc := range map[string]struct {
			second     int
			wantStatus int
		}{
			"an outage": {503, 503}, "a refusal": {401, 401}, "a missing page": {404, 200}, "a repeated page": {200, 200},
		} {
			status, models, err = list(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get(cursor) != "" {
					w.WriteHeader(tc.second)
				}
				fmt.Fprint(w, `{"data":[{"id":"m1"}],"has_more":true}`)
			})
			require.Equal(t, tc.wantStatus, status, name)
			require.True(t, status != http.StatusOK || err != nil, name)
			require.Empty(t, models, "%s never leaves a partial list", name)
		}
		for _, body := range []string{`{}`, `{"data":null}`, `{"data":[{"id":" "}]}`, `<html>`} {
			_, models, err = list(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
			require.Error(t, err, body)
			require.Empty(t, models)
		}
		_, models, err = list(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[{"id":"bare"}]`) })
		require.NoError(t, err)
		require.Len(t, models, 1)
		status, _, _ = list(func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.URL.Query().Get("moved"), "the credential must not follow a redirect")
			http.Redirect(w, r, "/v1/models?moved=1", http.StatusFound)
		})
		require.Equal(t, http.StatusFound, status)
	}
}

func TestCodexCatalogParityJudgesEachKeyOnItsOwnRoute(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		assert.Equal(t, "sk-ant-b", r.Header.Get("x-api-key"), "only the second key has this route")
		fmt.Fprint(w, `{"data":[{"id":"shared"},{"id":"only-b"}]}`)
	}))
	defer proxy.Close()
	var refused atomic.Bool
	catalog, baseURL := useLiveUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "sk-ant-a", r.Header.Get("x-api-key"))
		if refused.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"shared"},{"id":"only-a"}]}`)
	})
	ch := &model.Channel{Type: constant.ChannelTypeAnthropic, BaseURL: &baseURL, Key: "sk-ant-a\nsk-ant-b", Models: "shared,only-a,only-b,neither"}
	ch.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModeRandom}
	createLiveChannel(t, ch)
	require.NoError(t, ch.SetKeyProxy(1, ch.KeyProxyRef("sk-ant-b"), proxy.URL))
	require.NoError(t, db.Model(ch).Select("channel_info").Updates(ch).Error)
	require.NoError(t, catalog.Refresh(true))
	require.EqualValues(t, 1, proxied.Load())

	for _, cached := range []bool{true, false} {
		common.MemoryCacheEnabled = cached
		model.InitChannelCache()
		for name, key := range map[string]string{"only-a": "sk-ant-a", "only-b": "sk-ant-b"} {
			selected, err := model.GetRandomSatisfiedChannel("default", name, 0, nil)
			require.NoError(t, err)
			require.NotNil(t, selected, name)
			for range 8 {
				got, _, apiErr := selected.GetNextRelayKey(name, nil)
				require.Nil(t, apiErr)
				require.Equal(t, key, got, "a key that is not offered the model never takes it")
			}
		}
		selected, err := model.GetRandomSatisfiedChannel("default", "neither", 0, nil)
		require.NoError(t, err)
		require.Nil(t, selected)
	}
	require.ElementsMatch(t, []string{"shared", "only-a", "only-b"}, service.GetGroupsEnabledModels([]string{"default"}))

	// Losing one key leaves its sibling, and the channel stays enabled.
	refused.Store(true)
	require.NoError(t, catalog.Refresh(true))
	require.ElementsMatch(t, []string{"shared", "only-b"}, service.GetGroupsEnabledModels([]string{"default"}))
	_, _, apiErr := ch.GetNextRelayKey("only-a", nil)
	require.NotNil(t, apiErr)
	require.False(t, strings.HasPrefix(string(apiErr.GetErrorCode()), "channel:"), "a missing model must not disable the channel")
}

func TestCodexCatalogParityAnswers503BeforeTheFirstList(t *testing.T) {
	setupModelListControllerTestDB(t)
	withSelfUseModeEnabled(t)
	var down atomic.Bool
	down.Store(true)
	catalog, baseURL := useLiveUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"typed"},{"id":"claude-live"}]}`)
	})
	typed := createLiveChannel(t, &model.Channel{Type: constant.ChannelTypeOpenAI, BaseURL: &baseURL, Models: "typed,retired"})
	for _, cached := range []bool{true, false} {
		common.MemoryCacheEnabled = cached
		model.InitChannelCache()
		down.Store(true)
		model.LiveModels = service.NewLiveModelCatalog(ListUpstreamModels)
		catalog = model.LiveModels.(*service.LiveModelCatalog)
		for _, loaded := range []string{"never asked", "failed"} {
			for _, pinned := range []int{0, typed.Id} {
				_, status := selectionStatus("typed", pinned)
				require.Equal(t, http.StatusServiceUnavailable, status, loaded)
			}
			for _, channelType := range []int{constant.ChannelTypeOpenAI, constant.ChannelTypeAnthropic} {
				require.Equal(t, http.StatusServiceUnavailable, requestModelList(t, ListModels, channelType, "").Code)
				require.Equal(t, http.StatusServiceUnavailable, requestModelList(t, RetrieveModel, channelType, "typed").Code)
			}
			require.NoError(t, catalog.Refresh(true))
		}
		_, status := selectionStatus("unheard-of", 0)
		require.Equal(t, http.StatusNotFound, status, "no channel may ever serve this name")

		down.Store(false)
		require.NoError(t, catalog.Refresh(true))
		id, status := selectionStatus("typed", 0)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, typed.Id, id)
		_, status = selectionStatus("retired", typed.Id)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, map[string]struct{}{"typed": {}}, decodeListModelsResponse(t, requestModelList(t, ListModels, constant.ChannelTypeOpenAI, "")),
			"the administrator's choice, as far as the upstream offers it")
		require.Contains(t, requestModelList(t, RetrieveModel, constant.ChannelTypeOpenAI, "typed").Body.String(), `"id":"typed"`)
		for _, name := range []string{"retired", "claude-live", "gpt-4o"} {
			require.Contains(t, requestModelList(t, RetrieveModel, constant.ChannelTypeOpenAI, name).Body.String(), "model_not_found",
				"%s is not served, whatever a built-in list says", name)
		}
	}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	DashboardListModels(ctx)
	var dashboard struct{ Data map[int][]string }
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &dashboard))
	require.NotContains(t, dashboard.Data, constant.ChannelTypeAnthropic)
	require.NotContains(t, dashboard.Data, constant.ChannelTypeOpenAI)
	require.NotContains(t, dashboard.Data, constant.ChannelTypeGemini)
	require.Contains(t, dashboard.Data, constant.ChannelTypeAws)
}

func TestCodexCatalogParityServesWhateverTheUpstreamLists(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	withSelfUseModeEnabled(t)
	var list atomic.Value
	list.Store(`{"data":[{"id":"claude-new"}]}`)
	// A static OAuth token reaches the upstream through a header override.
	catalog, baseURL := useLiveUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secretKey || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, list.Load())
	})
	ch := createLiveChannel(t, &model.Channel{
		Type: constant.ChannelTypeAnthropic, BaseURL: &baseURL, ModelMapping: new(`{"claude-alias":"claude-new"}`),
		HeaderOverride: new(`{"Authorization":"Bearer {api_key}","anthropic-beta":"oauth-2025-04-20"}`),
		OtherSettings:  `{"serve_upstream_models":true}`,
	})
	var rows int64
	require.NoError(t, db.Model(&model.Ability{}).Count(&rows).Error)
	require.Zero(t, rows, "no name is stored for the channel")
	for _, cached := range []bool{true, false} {
		common.MemoryCacheEnabled = cached
		model.InitChannelCache()
		model.LiveModels = service.NewLiveModelCatalog(ListUpstreamModels)
		catalog = model.LiveModels.(*service.LiveModelCatalog)
		list.Store(`{"data":[{"id":"claude-new"}]}`)
		_, status := selectionStatus("claude-new", 0)
		require.Equal(t, http.StatusServiceUnavailable, status, "the name may be on the list still loading")
		require.NoError(t, catalog.Refresh(true))
		for _, name := range []string{"claude-new", "claude-alias", "claude-new@effort:high"} {
			id, status := selectionStatus(name, 0)
			require.Equal(t, http.StatusOK, status, name)
			require.Equal(t, ch.Id, id)
			require.True(t, model.IsChannelEnabledForGroupModel("default", name, ch.Id), name)
			require.False(t, model.IsChannelEnabledForGroupModel("vip", name, ch.Id), name)
		}
		_, status = selectionStatus("claude-old", 0)
		require.Equal(t, http.StatusNotFound, status)
		payload := decodeListModelsPayload(t, requestModelList(t, ListModels, constant.ChannelTypeOpenAI, ""))
		require.Len(t, payload.Data, 2)
		for _, item := range payload.Data {
			require.Equal(t, "claude", item.OwnedBy, item.Id)
		}
		require.Contains(t, pricingByModelName(model.GetPricing()), "claude-new")
		require.Contains(t, model.GetEnabledModels(), "claude-new")

		// The next list replaces the previous one everywhere at once.
		list.Store(`{"data":[{"id":"claude-next"}]}`)
		require.NoError(t, catalog.Refresh(true))
		require.Equal(t, map[string]struct{}{"claude-next": {}}, decodeListModelsResponse(t, requestModelList(t, ListModels, constant.ChannelTypeOpenAI, "")))
		require.NotContains(t, pricingByModelName(model.GetPricing()), "claude-new")
		_, status = selectionStatus("claude-new", 0)
		require.Equal(t, http.StatusNotFound, status)
	}
}

func TestCodexCatalogParitySavesAnEmptyModelList(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	for _, serveAll := range []bool{true, false} {
		ch := createLiveChannel(t, &model.Channel{Type: constant.ChannelTypeOpenAI, Name: "edit", Models: "typed"})
		body := fmt.Sprintf(`{"id":%d,"type":1,"name":"edit","group":"default","models":null,"settings":"{\"serve_upstream_models\":%t}"}`, ch.Id, serveAll)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(body))
		ctx.Set("id", 1)
		ctx.Set("role", common.RoleRootUser)
		UpdateChannel(ctx)
		require.Contains(t, recorder.Body.String(), `"success":true`)
		stored, err := model.GetChannelById(ch.Id, true)
		require.NoError(t, err)
		var rows int64
		require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", ch.Id).Count(&rows).Error)
		if serveAll {
			require.Empty(t, stored.Models)
			require.Zero(t, rows)
		} else {
			require.Equal(t, "typed", stored.Models, "without the switch an empty field still changes nothing")
			require.EqualValues(t, 1, rows)
		}
	}
}

func TestCodexCatalogParityReadsEveryDialect(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	source := `export const meta = {apiVersion: 1, key: "live-list", name: "Live", version: "1.0.0", author: {name: "Test"}, models: ["manifest"],
		relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/chat"}, {incoming_path: "/v1/models", upstream_path: "/vendor/models"}]};`
	_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister("live-list") })
	const openAIPage = `{"success":true,"object":"list","data":[{"id":"m1"},{"id":"m2"}]}`
	bearer := "Bearer " + secretKey
	route := `{"advanced_custom":{"advanced_routes":[{"incoming_path":"/v1/models","upstream_path":"/custom/list?view=all","converter":"none","auth":{"type":"query","name":"token","value":"{api_key}"}}]}}`
	for name, tc := range map[string]struct {
		channel         model.Channel
		path, cursor    string
		header, value   string
		first, second   string
		want, forbidden []string
	}{
		"DeepSeek":    {channel: model.Channel{Type: constant.ChannelTypeDeepSeek}, path: "/v1/models", header: "Authorization", value: bearer, first: openAIPage},
		"New API":     {channel: model.Channel{Type: constant.ChannelTypeNewAPI}, path: "/v1/models", header: "Authorization", value: bearer, first: openAIPage},
		"Sub2API":     {channel: model.Channel{Type: constant.ChannelTypeSub2API}, path: "/v1/models", header: "Authorization", value: bearer, first: openAIPage},
		"vLLM":        {channel: model.Channel{Type: constant.ChannelTypeVLLM}, path: "/v1/models", header: "Authorization", value: bearer, first: openAIPage},
		"Ali":         {channel: model.Channel{Type: constant.ChannelTypeAli}, path: "/compatible-mode/v1/models", header: "Authorization", value: bearer, first: openAIPage},
		"Zhipu":       {channel: model.Channel{Type: constant.ChannelTypeZhipu_v4}, path: "/api/paas/v4/models", header: "Authorization", value: bearer, first: openAIPage},
		"VolcEngine":  {channel: model.Channel{Type: constant.ChannelTypeVolcEngine}, path: "/api/v3/models", header: "Authorization", value: bearer, first: openAIPage},
		"Tencent":     {channel: model.Channel{Type: constant.ChannelTypeTencent}, path: "/v1/models", header: "Authorization", value: bearer, first: openAIPage},
		"Task plugin": {channel: model.Channel{Type: constant.ChannelTypeTaskPlugin, Setting: new(`{"task_plugin_key":"live-list"}`)}, path: "/vendor/models", header: "Authorization", value: bearer, first: openAIPage},
		"Gemini": {channel: model.Channel{Type: constant.ChannelTypeGemini, HeaderOverride: new(`{"X-Tenant":"t1"}`)}, path: "/v1beta/models", cursor: "pageToken", header: "x-goog-api-key", value: secretKey,
			first: `{"models":[{"name":"models/m1"}],"nextPageToken":"next page"}`, second: `{"models":[{"name":"models/m2"}]}`},
		"Cohere": {channel: model.Channel{Type: constant.ChannelTypeCohere}, path: "/v1/models", cursor: "page_token", header: "Authorization", value: bearer,
			first: `{"models":[{"name":"m1"}],"next_page_token":"next page"}`, second: `{"models":[{"name":"m2"}]}`},
		"Ollama": {channel: model.Channel{Type: constant.ChannelTypeOllama}, path: "/api/tags", header: "Authorization", value: bearer,
			first: `{"models":[{"name":"m1:latest"},{"name":"m2:7b"}]}`, want: []string{"m1:latest", "m2:7b"}, forbidden: []string{"m2"}},
		"Advanced Custom": {channel: model.Channel{Type: constant.ChannelTypeAdvancedCustom, OtherSettings: route}, path: "/custom/list", cursor: "after", header: "Authorization",
			first: `{"data":[{"id":"next page"}],"has_more":true}`, second: `{"data":[{"id":"m2"}]}`, want: []string{"next page", "m2"}},
	} {
		t.Run(name, func(t *testing.T) {
			var broken atomic.Bool
			catalog, baseURL := useLiveUpstreamAt(t, tc.path, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				assert.Equal(t, tc.value, r.Header.Get(tc.header))
				if tc.channel.Type == constant.ChannelTypeAdvancedCustom {
					assert.Equal(t, "all "+secretKey, query.Get("view")+" "+query.Get("token"))
				}
				if tc.channel.HeaderOverride != nil {
					assert.Equal(t, "t1", r.Header.Get("X-Tenant"))
				}
				if tc.cursor == "" || query.Get(tc.cursor) == "" {
					fmt.Fprint(w, tc.first)
					return
				}
				assert.Equal(t, "next page", query.Get(tc.cursor))
				if broken.Load() {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				fmt.Fprint(w, tc.second)
			})
			ch := tc.channel
			ch.BaseURL = &baseURL
			createLiveChannel(t, &ch)
			t.Cleanup(func() {
				require.NoError(t, db.Where("1 = 1").Delete(&model.Channel{}).Error)
				require.NoError(t, db.Where("1 = 1").Delete(&model.Ability{}).Error)
			})
			want := tc.want
			if want == nil {
				want = []string{"m1", "m2"}
			}
			if tc.cursor != "" {
				broken.Store(true)
				require.NoError(t, catalog.Refresh(true))
				require.Empty(t, service.GetGroupsEnabledModels([]string{"default"}), "half a list is no list")
				broken.Store(false)
			}
			require.NoError(t, catalog.Refresh(true))
			require.ElementsMatch(t, want, service.GetGroupsEnabledModels([]string{"default"}))
			fetched, err := fetchChannelUpstreamModelIDs(&ch)
			require.NoError(t, err)
			require.Equal(t, want, fetched, "the button reads the same list")
			for _, name := range append([]string{"manifest"}, tc.forbidden...) {
				require.False(t, model.IsChannelEnabledForGroupModel("default", name, ch.Id), name)
			}
			if ch.Type == constant.ChannelTypeTaskPlugin {
				channels, abilities, err := model.PluginReadChannels(context.Background(), []string{"default"}, 0)
				require.NoError(t, err)
				require.Len(t, channels, 1)
				require.Equal(t, "m1,m2", channels[0].Models, "the plugin's own routes see the live list too")
				require.Len(t, abilities[ch.Id], 2)
			}
			if ch.Type == constant.ChannelTypeOllama {
				require.True(t, model.IsChannelEnabledForGroupModel("default", "m1", ch.Id), "the bare name is the latest tag")
			}
		})
	}
}

func TestCodexCatalogParityWithoutAnyListRoute(t *testing.T) {
	setupModelListControllerTestDB(t)
	catalog, baseURL := useLiveUpstreamAt(t, "", func(http.ResponseWriter, *http.Request) { t.Error("nothing to ask") })
	for name, ch := range map[string]*model.Channel{
		"signed Tencent key": {Type: constant.ChannelTypeTencent, Key: "sk-ant|id|key"},
		"no custom route":    {Type: constant.ChannelTypeAdvancedCustom, OtherSettings: `{"advanced_custom":{"advanced_routes":[{"incoming_path":"/v1/chat/completions","upstream_path":"/chat","converter":"none"}]}}`},
		"no live type":       {Type: constant.ChannelTypeAzure},
	} {
		ch.BaseURL, ch.Models = &baseURL, "typed-"+strings.ReplaceAll(name, " ", "-")
		ch.Name = name
		createLiveChannel(t, ch)
	}
	require.NoError(t, catalog.Refresh(true))
	require.ElementsMatch(t, []string{"typed-signed-Tencent-key", "typed-no-custom-route", "typed-no-live-type"},
		service.GetGroupsEnabledModels([]string{"default"}), "the configured names are all there is")
}

func TestCodexCatalogParityEmptyListFollowsTheUpstream(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.SystemTask{}, &model.AuditLog{}))
	catalog, baseURL := useLiveUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"typed"},{"id":"upstream-image"},{"id":"upstream-chat"}]}`)
	})
	published := func(cached bool) []string {
		common.MemoryCacheEnabled = cached
		model.InitChannelCache()
		require.NoError(t, catalog.Refresh(true))
		return service.GetGroupsEnabledModels([]string{"default"})
	}
	all := []string{"typed", "upstream-image", "upstream-chat"}
	for name, tc := range map[string]struct {
		fields string
		want   []string
	}{
		"no models at all":        {``, all},
		"an empty list":           {`,"models":"","settings":"{}"`, all},
		"an explicit false":       {`,"settings":"{\"serve_upstream_models\":false}"`, nil},
		"a restriction":           {`,"models":"typed,gone"`, []string{"typed"}},
		"a restriction and false": {`,"models":"typed,gone","settings":"{\"serve_upstream_models\":false}"`, []string{"typed"}},
		"names and explicit true": {`,"models":"typed,gone","settings":"{\"serve_upstream_models\":true}"`, all},
	} {
		body := fmt.Sprintf(`{"mode":"single","channel":{"type":20,"name":"created","key":%q,"base_url":%q,"group":"default"%s}}`, secretKey, baseURL, tc.fields)
		response, raw := callChannelAPI(t, AddChannel, http.MethodPost, "/api/channel/", body)
		require.True(t, response.Success, raw)
		for _, cached := range []bool{true, false} {
			require.ElementsMatch(t, tc.want, published(cached), name)
			_, status := selectionStatus("upstream-chat", 0)
			require.Equal(t, len(tc.want) == len(all), status == http.StatusOK, name)
		}
		var ch model.Channel
		require.NoError(t, db.First(&ch).Error)
		added, _, err := collectPendingUpstreamModelChanges(&ch, ch.GetOtherSettings())
		require.NoError(t, err)
		if len(tc.want) == len(all) {
			require.Empty(t, added, "%s: naming the models would restrict the channel", name)
		} else {
			require.NotEmpty(t, added, name)
		}
		configured, err := model.GetConfiguredModelChannels()
		require.NoError(t, err)
		connections, err := model.GetModelConnections()
		require.NoError(t, err)
		require.Len(t, connections, len(tc.want), "%s: the model page shows what is served", name)
		for _, connection := range connections {
			require.Equal(t, "created", connection.ChannelName)
			require.Contains(t, configured, connection.Model)
		}
		require.NoError(t, db.Where("1 = 1").Delete(&model.Channel{}).Error)
		require.NoError(t, db.Where("1 = 1").Delete(&model.Ability{}).Error)
	}

	unnamed := createLiveChannel(t, &model.Channel{Type: constant.ChannelTypeOpenRouter, BaseURL: &baseURL})
	name, err := upstreamTestModel(unnamed)
	require.NoError(t, err)
	require.Equal(t, "typed", name, "a channel test asks for a model the upstream lists")
	require.NoError(t, db.Delete(unnamed).Error)
}

func TestCodexCatalogParityNeverWidensARestriction(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.SystemTask{}, &model.AuditLog{}))
	catalog, baseURL := useLiveUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"other"}]}`)
	})
	for name, empty := range map[string]func(ch *model.Channel){
		"an edit with a blank field": func(ch *model.Channel) {
			response, raw := callChannelAPI(t, UpdateChannel, http.MethodPut, "/api/channel/",
				fmt.Sprintf(`{"id":%d,"type":20,"name":"edited","group":"default","models":""}`, ch.Id))
			require.True(t, response.Success, raw)
		},
		"applying the detected removals": func(ch *model.Channel) {
			settings := ch.GetOtherSettings()
			settings.UpstreamModelUpdateLastRemovedModels = []string{"typed"}
			ch.SetOtherSettings(settings)
			_, removed, _, _, _, err := applyChannelUpstreamModelUpdates(ch, nil, nil, []string{"typed"})
			require.NoError(t, err)
			require.Equal(t, []string{"typed"}, removed)
		},
		"deleting the model": func(ch *model.Channel) {
			record := &model.Model{ModelName: "typed", Status: 1}
			require.NoError(t, db.Create(record).Error)
			_, err := model.DeleteModelMetadata([]int{record.Id}, true, false)
			require.NoError(t, err)
		},
	} {
		ch := createLiveChannel(t, &model.Channel{Type: constant.ChannelTypeOpenRouter, BaseURL: &baseURL, Name: name, Models: "typed"})
		empty(ch)
		for _, cached := range []bool{true, false} {
			common.MemoryCacheEnabled = cached
			model.InitChannelCache()
			require.NoError(t, catalog.Refresh(true))
			require.Empty(t, service.GetGroupsEnabledModels([]string{"default"}), "%s must not open the channel", name)
		}
		require.NoError(t, db.Where("1 = 1").Delete(&model.Channel{}).Error)
		require.NoError(t, db.Where("1 = 1").Delete(&model.Ability{}).Error)
	}
}

func TestCodexCatalogParitySuggestsNothingForLiveTypes(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ChannelListModels(ctx)
	var suggestions struct {
		Data []struct{ Id string }
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &suggestions))
	offered := map[string]bool{}
	for _, item := range suggestions.Data {
		offered[item.Id] = true
	}
	require.NotEmpty(t, offered, "Azure, AWS and others have no list to read")
	for _, name := range []string{"deepseek-v4-pro-max", "yi-spark", "claude-old"} {
		require.False(t, offered[name], name)
	}

	recorder = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(recorder)
	DashboardListModels(ctx)
	var dashboard struct{ Data map[int][]string }
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &dashboard))
	require.NotEmpty(t, dashboard.Data)
	for channelType := range dashboard.Data {
		require.False(t, model.HasLiveModels(channelType), "type %d", channelType)
	}
}

func TestCodexCatalogParityExposesTaskAliasesOfUnnamedChannels(t *testing.T) {
	setupModelListControllerTestDB(t)
	_, err := jsplugin.DefaultRegistry.Register(`
export const meta = {apiVersion: 1, key: "live-alias", name: "Bind", version: "1.0.0", author: {name: "Test"}, models: ["live-declared"], fetchMode: "per_task"};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
`, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister("live-alias") })
	mapping := `{"live-video":"live-declared"}`
	for name, tc := range map[string]struct {
		settings string
		want     bool
	}{"follows its upstream": {"", true}, "names nothing on purpose": {`{"serve_upstream_models":false}`, false}} {
		ch := createLiveChannel(t, &model.Channel{Type: constant.ChannelTypeNewAPI, BaseURL: new("https://upstream.example"), ModelMapping: &mapping, OtherSettings: tc.settings})
		model.InitChannelCache()
		_, ok := model.ResolveTaskModelAlias(jsplugin.DefaultRegistry.Generation(), "live-video")
		require.Equal(t, tc.want, ok, name)
		require.NoError(t, model.DB.Delete(ch).Error)
	}
	model.InitChannelCache()
}

func TestCodexCatalogParityFormKnowsTheSameTypes(t *testing.T) {
	source, err := os.ReadFile("../web/src/features/channels/constants.ts")
	require.NoError(t, err)
	_, list, ok := strings.Cut(string(source), "export const MODEL_FETCHABLE_TYPES = new Set([")
	require.True(t, ok)
	list, _, _ = strings.Cut(list, "])")
	list = strings.NewReplacer("CHANNEL_TYPE_VLLM", "62", "CHANNEL_TYPE_SGLANG", "63").Replace(list)
	offered := map[int]bool{}
	for entry := range strings.SplitSeq(list, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			channelType, err := strconv.Atoi(entry)
			require.NoError(t, err)
			offered[channelType] = true
		}
	}
	for channelType := range constant.ChannelTypeDummy {
		require.Equal(t, model.HasLiveModels(channelType), offered[channelType], "type %d", channelType)
	}
}
