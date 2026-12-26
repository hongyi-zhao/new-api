package controller

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	routedto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1/models", r.URL.Path)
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

func modelListRequest(t *testing.T, handler func(*gin.Context, int), channelType int, name string) *httptest.ResponseRecorder {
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
				require.Equal(t, http.StatusServiceUnavailable, modelListRequest(t, ListModels, channelType, "").Code)
				require.Equal(t, http.StatusServiceUnavailable, modelListRequest(t, RetrieveModel, channelType, "typed").Code)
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
		require.Equal(t, map[string]struct{}{"typed": {}}, decodeListModelsResponse(t, modelListRequest(t, ListModels, constant.ChannelTypeOpenAI, "")),
			"the administrator's choice, as far as the upstream offers it")
		require.Contains(t, modelListRequest(t, RetrieveModel, constant.ChannelTypeOpenAI, "typed").Body.String(), `"id":"typed"`)
		for _, name := range []string{"retired", "claude-live", "gpt-4o"} {
			require.Contains(t, modelListRequest(t, RetrieveModel, constant.ChannelTypeOpenAI, name).Body.String(), "model_not_found",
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
	require.Contains(t, dashboard.Data, constant.ChannelTypeGemini)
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
		payload := decodeListModelsPayload(t, modelListRequest(t, ListModels, constant.ChannelTypeOpenAI, ""))
		require.Len(t, payload.Data, 2)
		for _, item := range payload.Data {
			require.Equal(t, "claude", item.OwnedBy, item.Id)
		}
		require.Contains(t, pricingByModelName(model.GetPricing()), "claude-new")
		require.Contains(t, model.GetEnabledModels(), "claude-new")

		// The next list replaces the previous one everywhere at once.
		list.Store(`{"data":[{"id":"claude-next"}]}`)
		require.NoError(t, catalog.Refresh(true))
		require.Equal(t, map[string]struct{}{"claude-next": {}}, decodeListModelsResponse(t, modelListRequest(t, ListModels, constant.ChannelTypeOpenAI, "")))
		require.NotContains(t, pricingByModelName(model.GetPricing()), "claude-new")
		_, status = selectionStatus("claude-new", 0)
		require.Equal(t, http.StatusNotFound, status)
	}
	result := testChannel(context.Background(), ch, 1, "", "", false)
	require.ErrorContains(t, result.localErr, "choose a test model", "no built-in name is tested")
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
