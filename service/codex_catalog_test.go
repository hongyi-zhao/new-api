package service

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexCatalogSchedulingRespectsPinAndFailedCredentials(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.SystemTask{}))
	before := model.CurrentRequestPolicy().Options["ChannelSchedule"]
	saved := common.OptionMap
	common.OptionMap = maps.Clone(model.CurrentRequestPolicy().Options)
	t.Cleanup(func() {
		require.NoError(t, model.UpdateOption("ChannelSchedule", before))
		common.OptionMap = saved
	})
	a := &model.Channel{Id: 8111, Type: constant.ChannelTypeCodex, Key: "first", Group: "default", Models: "chat", Status: common.ChannelStatusEnabled}
	b := &model.Channel{Id: 8112, Type: constant.ChannelTypeCodex, Key: "second", Group: "default", Models: "chat", Status: common.ChannelStatusEnabled}
	for _, ch := range []*model.Channel{a, b} {
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}
	model.InitChannelCache()
	old := model.CodexCatalogAllows
	model.CodexCatalogAllows = func(_ *model.Channel, name string) bool { return name == "chat" }
	t.Cleanup(func() { model.CodexCatalogAllows = old })
	ObserveCodexQuota(a, []byte(`{"plan_type":"free","rate_limit":{"primary_window":{"used_percent":2,"reset_after_seconds":120},"secondary_window":{"used_percent":95,"reset_after_seconds":7200}}}`))
	ObserveCodexQuota(b, []byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":30,"reset_after_seconds":3600}}}`))
	t.Cleanup(func() { ObserveCodexQuota(a, []byte(`{"rate_limit":{"allowed":true}}`)) })
	for _, tc := range []struct {
		strategy string
		want     int
		pin      bool
	}{
		{"balance", b.Id, false}, {"free", a.Id, false}, {"reset", a.Id, false}, {"free", b.Id, true},
	} {
		require.NoError(t, model.UpdateOption("ChannelSchedule", `{"strategy":"`+tc.strategy+`","channels":[]}`))
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		if tc.pin {
			GetChannelConstraints(ctx).AddPin(dto.ChannelPin{ChannelId: b.Id, Source: dto.PinSourceToken, Rank: dto.PinRankToken, RetryMode: dto.PinRetrySingleAttempt})
		}
		selected, _, err := SelectChannelForRequest(ctx, "chat", &RetryParam{Ctx: ctx, TokenGroup: "default", ModelName: "chat"})
		require.Nil(t, err)
		require.Equal(t, tc.want, selected.Id)
	}
	ObserveCodexQuota(a, []byte(`{"plan_type":"free","rate_limit":{"allowed":false,"primary_window":{"used_percent":100,"reset_after_seconds":120}}}`))
	selected, err := model.GetRandomSatisfiedChannel("default", "chat", 0, nil)
	require.NoError(t, err)
	require.Equal(t, b.Id, selected.Id, "a depleted free account cannot win the free preference")
}

func TestCodexCatalogRoutesByAccountAndPlan(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	t.Setenv("LOG_SQL_DSN", "")
	oldDB, master := model.LOG_DB, common.IsMasterNode
	t.Cleanup(func() { model.LOG_DB, common.IsMasterNode = oldDB, master })
	common.IsMasterNode = false
	require.NoError(t, model.InitLogDB()) // initialize dialect-specific group quoting on this in-memory DB
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
	t.Setenv("CODEX_CLIENT_VERSION", "0.179.0")
	var downgrade atomic.Bool
	var drained atomic.Bool
	var rejected atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("ChatGPT-Account-Id")
		if r.Method != http.MethodGet || (id != "alpha" && id != "beta") ||
			r.Header.Get("Authorization") != "Bearer fake-"+id {
			rejected.Add(1)
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/backend-api/codex/models":
			if r.URL.Query().Get("client_version") != "0.179.0" {
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, `{"models":[
				{"slug":"common","visibility":"list","available_in_plans":["free","prolite"]},
				{"slug":"review","visibility":"hide","available_in_plans":["prolite"]},
				{"slug":"premium","available_in_plans":["prolite"]},
				{"slug":"unapproved","available_in_plans":["prolite"]},
				{"slug":"blocked","supported_in_api":false},
				{"slug":"empty","available_in_plans":[]}
			]}`)
		case "/backend-api/wham/usage":
			plan := "free"
			if id == "beta" && !downgrade.Load() {
				plan = "prolite"
			}
			used := 3
			if id == "alpha" && drained.Load() {
				used = 100
			}
			fmt.Fprintf(w, `{"plan_type":%q,"account_id":%q,"rate_limit":{"primary_window":{"used_percent":1},"secondary_window":{"used_percent":%d,"reset_after_seconds":3600}}}`, plan, id, used)
		default:
			rejected.Add(1)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	mapping := `{"alias":"middle","middle":"premium","cycle":"loop","loop":"cycle"}`
	var accounts []*model.Channel
	for i, id := range []string{"alpha", "beta", "multiple"} {
		priority := int64(20 - i)
		ch := &model.Channel{
			Id: 100 + i, Name: id, Type: constant.ChannelTypeCodex, Status: common.ChannelStatusEnabled,
			Key:    fmt.Sprintf(`{"access_token":"fake-%s","account_id":"%s"}`, id, id),
			Models: "common,premium,alias,cycle,review,blocked,empty", Group: "default", BaseURL: &srv.URL,
			ModelMapping: &mapping, Priority: &priority,
		}
		ch.ChannelInfo.IsMultiKey = i == 2
		require.NoError(t, ch.Insert())
		accounts = append(accounts, ch)
	}
	createChannelSelectAutoGroupsChannel(t, db, 103, "default", "gpt-image-independent")
	createChannelSelectAutoGroupsChannel(t, db, 104, "vip", "premium")
	model.InitChannelCache()
	old := model.CodexCatalogAllows
	model.CodexCatalogAllows = liveCodex.allows
	t.Cleanup(func() {
		model.CodexCatalogAllows = old
		liveCodex.byID = make(map[int]codexSnapshot)
	})
	req := require.New(t)
	req.False(liveCodex.allows(accounts[1], "premium"))
	req.NoError(liveCodex.refresh(true))
	req.Zero(rejected.Load())
	items, err := FetchCodexChannelModels(accounts[0])
	req.NoError(err)
	req.Equal([]string{"common"}, items)
	req.False(liveCodex.allows(accounts[1], "unapproved"))
	req.False(liveCodex.allows(accounts[2], "common"))
	req.True(liveCodex.allows(accounts[1], "review"))
	for _, cached := range []bool{true, false} {
		common.MemoryCacheEnabled = cached
		for _, name := range []string{"premium", "alias", "premium@effort:high", "review"} {
			ch, err := model.GetRandomSatisfiedChannel("default", name, 0, nil)
			req.NoError(err)
			req.NotNil(ch, name)
			req.Equal(101, ch.Id)
		}
		for _, name := range []string{"cycle", "blocked", "empty", "unapproved", "premium@high"} {
			ch, err := model.GetRandomSatisfiedChannel("default", name, 0, nil)
			req.NoError(err)
			req.Nil(ch)
		}
		ch, err := model.GetRandomSatisfiedChannel("default", "common", 0, nil)
		req.NoError(err)
		req.NotNil(ch)
		req.Equal(100, ch.Id)
	}
	drained.Store(true)
	req.NoError(liveCodex.refresh(false))
	ObserveCodexQuota(accounts[0], []byte(`{"rate_limit":{"primary_window":{"used_percent":1}}}`))
	for _, cached := range []bool{true, false} {
		common.MemoryCacheEnabled = cached
		ch, err := model.GetRandomSatisfiedChannel("default", "common", 0, nil)
		req.NoError(err)
		req.NotNil(ch)
		req.Equal(101, ch.Id)
	}
	ObserveCodexQuota(accounts[0], []byte(`{"rate_limit":{"allowed":true}}`))
	ch, err := model.GetRandomSatisfiedChannel("default", "common", 0, nil)
	req.NoError(err)
	req.NotNil(ch)
	req.Equal(100, ch.Id)
	drained.Store(false)
	req.ElementsMatch([]string{"common", "premium", "alias", "gpt-image-independent"}, GetGroupsEnabledModels([]string{"default"}))
	downgrade.Store(true)
	req.NoError(liveCodex.refresh(false))
	ok, why := model.ChannelSatisfiesFilters(accounts[1], "premium", nil)
	req.False(ok)
	req.Equal("codex_catalog", string(why))
	req.ElementsMatch([]string{"common", "gpt-image-independent"}, GetGroupsEnabledModels([]string{"default"}))
	req.ElementsMatch([]string{"premium"}, GetGroupsEnabledModels([]string{"vip"}))
	downgrade.Store(false)
	req.NoError(liveCodex.refresh(false))
	req.True(liveCodex.allows(accounts[1], "premium"))
	liveCodex.reject(101, "old", "alias", 404, "model_not_found")
	liveCodex.reject(101, accounts[1].Key, "alias", 403, "unrelated")
	liveCodex.reject(101, accounts[1].Key, "alias", 500, "model_not_found")
	req.True(liveCodex.allows(accounts[1], "premium"))
	liveCodex.reject(101, accounts[1].Key, "alias", 404, "model_not_found")
	req.NoError(liveCodex.refresh(true))
	req.False(liveCodex.allows(accounts[1], "alias"))
	req.False(liveCodex.allows(accounts[1], "premium"))
	req.True(liveCodex.allows(accounts[1], "common"))
	req.Zero(rejected.Load())
}

func TestCodexCatalogFailureBoundaries(t *testing.T) {
	catalog := &codexCatalog{byID: map[int]codexSnapshot{}}
	ch := &model.Channel{Id: 30, Type: constant.ChannelTypeCodex, Status: common.ChannelStatusEnabled, Models: "x", Key: "a"}
	items := []codexModel{{Slug: "x"}}
	now := time.Now()
	catalog.record(ch, items, 200, nil, now)
	catalog.record(ch, nil, 503, nil, now)
	require.True(t, catalog.allows(ch, "x"))
	ch.Key = "b"
	require.False(t, catalog.allows(ch, "x"))
	catalog.record(ch, nil, 503, nil, now)
	require.False(t, catalog.allows(ch, "x"))
	for _, status := range []int{401, 403, 200} {
		catalog.record(ch, items, 200, nil, now)
		catalog.record(ch, nil, status, nil, now)
		require.False(t, catalog.allows(ch, "x"))
	}
	catalog.record(ch, items, 200, nil, now.Add(-6*time.Minute))
	require.False(t, catalog.allows(ch, "x"))
}

func TestCodexCatalogNoRedirectOrUnknownPlan(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("ChatGPT-Account-Id") {
		case "redirect":
			http.Redirect(w, r, other.URL, 302)
		case "invalid":
			fmt.Fprint(w, `{}`)
		case "unknown":
			fmt.Fprint(w, `{"models":[{"slug":"x","available_in_plans":["pro"]}]}`)
		}
	}))
	defer srv.Close()
	for _, id := range []string{"redirect", "invalid", "unknown"} {
		status, models, err := FetchCodexModels(context.Background(), srv.Client(), srv.URL, &CodexOAuthKey{AccessToken: "fake", AccountID: id}, "0.179.0")
		require.Empty(t, models)
		require.True(t, status != 200 || err != nil)
	}
	require.False(t, redirected.Load())
}
