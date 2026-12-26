package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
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
	useLiveModels(t, func(context.Context, *model.Channel, string) (int, []LiveModel, error) { return 0, nil, nil })
	for _, ch := range []*model.Channel{a, b} {
		liveModels.record(ch, ch.Key, http.StatusOK, []LiveModel{{"chat", true}}, nil, time.Now())
	}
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
	useLiveModels(t, func(context.Context, *model.Channel, string) (int, []LiveModel, error) {
		return http.StatusNotFound, nil, nil // the independent providers publish no list
	})
	req := require.New(t)
	req.False(liveModelServed(accounts[1], "premium"))
	req.NoError(liveModels.Refresh(false))
	req.Zero(rejected.Load())
	items, err := FetchCodexChannelModels(accounts[0])
	req.NoError(err)
	req.Equal([]string{"common"}, items)
	req.False(liveModelServed(accounts[1], "unapproved"))
	req.False(liveModelServed(accounts[2], "common"))
	req.True(liveModelServed(accounts[1], "review"))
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
	req.NoError(liveModels.Refresh(true))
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
	req.NoError(liveModels.Refresh(true))
	ok, why := model.ChannelSatisfiesFilters(accounts[1], "premium", nil)
	req.False(ok)
	req.Equal(dto.FilterModelCatalog, why)
	req.ElementsMatch([]string{"common", "gpt-image-independent"}, GetGroupsEnabledModels([]string{"default"}))
	req.ElementsMatch([]string{"premium"}, GetGroupsEnabledModels([]string{"vip"}))
	downgrade.Store(false)
	req.NoError(liveModels.Refresh(true))
	req.True(liveModelServed(accounts[1], "premium"))
	liveModels.reject(101, "old", "alias", 404, "model_not_found")
	liveModels.reject(101, accounts[1].Key, "alias", 403, "unrelated")
	liveModels.reject(101, accounts[1].Key, "alias", 500, "model_not_found")
	req.True(liveModelServed(accounts[1], "premium"))
	liveModels.reject(101, accounts[1].Key, "alias", 404, "model_not_found")
	req.NoError(liveModels.Refresh(false))
	req.False(liveModelServed(accounts[1], "alias"))
	req.False(liveModelServed(accounts[1], "premium"))
	req.True(liveModelServed(accounts[1], "common"))
	req.Zero(rejected.Load())
}

// useLiveModels installs a fresh catalog for one test.
func useLiveModels(t *testing.T, list LiveModelLister) {
	t.Helper()
	oldCatalog, oldModels := liveModels, model.LiveModels
	liveModels = NewLiveModelCatalog(list)
	model.LiveModels = liveModels
	t.Cleanup(func() { liveModels, model.LiveModels = oldCatalog, oldModels })
}

func liveModelServed(ch *model.Channel, name string) bool {
	return liveModels.State(ch, ch.Key, name) == model.LiveModelServed
}

func TestCodexCatalogFailureBoundaries(t *testing.T) {
	setupChannelSelectAutoGroupsTest(t)
	for _, channelType := range []int{constant.ChannelTypeCodex, constant.ChannelTypeAnthropic, constant.ChannelTypeOpenAI} {
		t.Run(constant.GetChannelTypeName(channelType), func(t *testing.T) {
			useLiveModels(t, nil)
			ch := &model.Channel{Id: 30, Type: channelType, Status: common.ChannelStatusEnabled, Models: "x", Key: "a", BaseURL: new("https://one.example")}
			items := []LiveModel{{"x", true}}
			now := time.Now()
			state := func() model.LiveModelState { return liveModels.State(ch, ch.Key, "x") }
			due := func() time.Duration { return liveModels.polls[liveCredentialID(ch, ch.Key)].due.Sub(now) }

			require.Equal(t, model.LiveModelUnknown, state(), "nothing is known before the first list")
			for _, status := range []int{0, 408, 429, 500, 503} {
				liveModels.record(ch, ch.Key, 200, items, nil, now)
				require.Equal(t, time.Minute, due())
				liveModels.record(ch, ch.Key, status, nil, nil, now)
				require.Equal(t, 15*time.Second, due())
				require.Equal(t, model.LiveModelServed, state(), "status %d keeps the last list", status)
			}
			liveModels.record(ch, ch.Key, 200, nil, errors.New("incomplete"), now)
			require.Equal(t, model.LiveModelServed, state(), "an unreadable answer is no list")

			for _, status := range []int{401, 403, 302} {
				liveModels.record(ch, ch.Key, 200, items, nil, now)
				liveModels.record(ch, ch.Key, status, nil, nil, now)
				require.Equal(t, model.LiveModelAbsent, state(), "status %d withdraws the models", status)
				liveModels.record(ch, ch.Key, 503, nil, nil, now)
				require.Equal(t, model.LiveModelAbsent, state(), "an outage does not undo the refusal")
			}
			liveModels.record(ch, ch.Key, 200, nil, nil, now)
			require.Equal(t, model.LiveModelAbsent, state(), "an empty list is an answer")

			for _, change := range []func(){func() { ch.Key = "b" }, func() { ch.BaseURL = new("https://two.example") }} {
				liveModels.record(ch, ch.Key, 200, items, nil, now)
				change()
				liveModels.record(ch, ch.Key, 503, nil, nil, now)
				require.Equal(t, model.LiveModelUnknown, state(), "another credential or address starts over")
			}
			liveModels.record(ch, ch.Key, 200, items, nil, now.Add(-5*time.Minute))
			liveModels.record(ch, ch.Key, 503, nil, nil, now)
			require.Equal(t, model.LiveModelUnknown, state(), "the last list expires after five minutes")
		})
	}
}

func TestCodexCatalogWithoutListEndpoint(t *testing.T) {
	setupChannelSelectAutoGroupsTest(t)
	useLiveModels(t, nil)
	for _, status := range []int{404, 405, 501} {
		ch := &model.Channel{
			Id: status, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "a", Models: "typed, alias",
			ModelMapping: new(`{"alias":"target","unnamed":"target"}`), OtherSettings: `{"serve_upstream_models":true}`,
		}
		liveModels.record(ch, ch.Key, status, nil, nil, time.Now())
		require.Equal(t, []string{"typed", "alias"}, liveModels.Published(ch, ch.Key))
		require.False(t, liveModelServed(ch, "unnamed"), "only the configured names are left")

		codex := &model.Channel{Id: status, Type: constant.ChannelTypeCodex, Status: common.ChannelStatusEnabled, Key: "a", Models: "typed"}
		liveModels.record(codex, codex.Key, status, nil, nil, time.Now())
		require.False(t, liveModelServed(codex, "typed"), "Codex always has a list")
	}
}

func TestCodexCatalogNamesFollowMappingAndSwitch(t *testing.T) {
	setupChannelSelectAutoGroupsTest(t)
	useLiveModels(t, nil)
	ch := &model.Channel{
		Id: 40, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Key: "a", Models: "claude-a,alias,gone,missing",
		ModelMapping: new(`{"alias":"middle","middle":"claude-b","missing":"claude-z","extra":"claude-b","claude-c":"claude-z","loop":"pool","pool":"loop"}`),
	}
	items := []LiveModel{{"claude-a", true}, {"claude-b", true}, {"claude-c", true}, {"claude-hidden", false}}
	liveModels.record(ch, ch.Key, 200, items, nil, time.Now())
	require.Equal(t, []string{"claude-a", "alias"}, liveModels.Published(ch, ch.Key), "configured names whose target is listed")
	require.True(t, liveModelServed(ch, "claude-a@effort:high"))
	for _, name := range []string{"gone", "missing", "claude-b", "extra", "loop"} {
		require.False(t, liveModelServed(ch, name), name)
	}

	// Turning the switch on needs no new list.
	ch.OtherSettings = `{"serve_upstream_models":true}`
	require.Equal(t, []string{"claude-a", "alias", "extra", "middle", "claude-b"}, liveModels.Published(ch, ch.Key))
	require.True(t, liveModelServed(ch, "claude-hidden"), "callable but not advertised")
	for _, name := range []string{"gone", "missing", "loop", "claude-c"} {
		require.False(t, liveModelServed(ch, name), name)
	}
	ch.Models, ch.ModelMapping = "", new("{broken")
	require.Empty(t, liveModels.Published(ch, ch.Key), "a malformed mapping never expands access")
}

// Some adaptors take a switch off the name before they ask the upstream.
func TestCodexCatalogJudgesTheNameAnAdaptorSends(t *testing.T) {
	setupChannelSelectAutoGroupsTest(t)
	useLiveModels(t, nil)
	for channelType, tc := range map[int]struct{ listed, served, absent string }{
		constant.ChannelTypeXai:        {"grok-4", "grok-4-search", "grok-5-search"},
		constant.ChannelTypeVolcEngine: {"deepseek-v3", "deepseek-v3-thinking", "doubao-thinking"},
		constant.ChannelTypeOllama:     {"llama:latest", "llama", "qwen"},
	} {
		for _, configured := range []string{"", tc.served + "," + tc.absent} {
			ch := &model.Channel{Id: channelType, Type: channelType, Status: common.ChannelStatusEnabled, Key: "a", Models: configured}
			liveModels.record(ch, ch.Key, 200, []LiveModel{{tc.listed, true}}, nil, time.Now())
			require.True(t, liveModelServed(ch, tc.served), tc.served)
			require.False(t, liveModelServed(ch, tc.absent), tc.absent)
			want := []string{tc.listed}
			if configured != "" {
				want = []string{tc.served}
			}
			require.Equal(t, want, liveModels.Published(ch, ch.Key))
		}
	}
}

func TestCodexCatalogStartsOverWhenTheListRouteChanges(t *testing.T) {
	for _, channelType := range []int{constant.ChannelTypeAdvancedCustom, constant.ChannelTypeVLLM, constant.ChannelTypeSGLang} {
		setupChannelSelectAutoGroupsTest(t)
		useLiveModels(t, nil)
		custom := &model.Channel{Id: 60, Type: channelType, Key: "a", Status: common.ChannelStatusEnabled, OtherSettings: `{"advanced_custom":{"advanced_routes":[1]}}`}
		liveModels.record(custom, custom.Key, 200, []LiveModel{{"x", true}}, nil, time.Now())
		custom.OtherSettings = `{"upstream_model_update_last_check_time":5,"advanced_custom":{"advanced_routes":[1]}}`
		_, known := liveModels.entries[liveCredentialID(custom, custom.Key)]
		require.True(t, known, "other settings do not matter")
		custom.OtherSettings = `{"advanced_custom":{"advanced_routes":[2]}}`
		_, known = liveModels.entries[liveCredentialID(custom, custom.Key)]
		require.False(t, known)
	}
}

func TestCodexCatalogCoalescesFetches(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	var calls atomic.Int32
	entered, release := make(chan struct{}, 64), make(chan struct{})
	useLiveModels(t, func(ctx context.Context, _ *model.Channel, _ string) (int, []LiveModel, error) {
		calls.Add(1)
		_, bounded := ctx.Deadline()
		assert.True(t, bounded)
		entered <- struct{}{}
		<-release
		return 200, []LiveModel{{"x", true}}, nil
	})
	ch := &model.Channel{Id: 50, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "a", Models: "x", Group: "default"}
	require.NoError(t, db.Create(ch).Error)
	started, err := liveModels.poll(false)
	require.NoError(t, err)
	<-entered
	var requests sync.WaitGroup
	for range 32 {
		requests.Go(func() {
			assert.Equal(t, model.LiveModelUnknown, liveModels.State(ch, ch.Key, "x"))
			_, err := liveModels.poll(true)
			assert.NoError(t, err)
		})
	}
	requests.Wait()
	close(release)
	started.Wait()
	require.EqualValues(t, 1, calls.Load(), "one call answers every request")
	require.True(t, liveModelServed(ch, "x"))
	require.NoError(t, liveModels.Refresh(false))
	require.EqualValues(t, 1, calls.Load(), "a fresh list is not read again")
	require.False(t, liveModels.anyDue(time.Now()))
	require.True(t, liveModels.anyDue(time.Now().Add(time.Minute)))

	require.NoError(t, db.Delete(ch).Error)
	require.NoError(t, liveModels.Refresh(false))
	require.Empty(t, liveModels.entries)
	require.Empty(t, liveModels.polls)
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
