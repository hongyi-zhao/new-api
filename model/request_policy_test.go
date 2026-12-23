package model

import (
	"errors"
	"maps"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestRequestPolicyDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "policy_test_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			previousDB, previousType, previousSnapshot := DB, common.MainDatabaseType(), CurrentRequestPolicy()
			common.OptionMapRWMutex.Lock()
			previousOptions := maps.Clone(common.OptionMap)
			common.OptionMap = maps.Clone(previousSnapshot.Options)
			common.OptionMapRWMutex.Unlock()
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(&Option{}, &SystemTask{}))
				for k, v := range previousSnapshot.Options {
					require.NoError(t, updateOptionMap(k, v))
				}
				requestPolicySnapshot.Store(previousSnapshot)
				common.OptionMapRWMutex.Lock()
				common.OptionMap = previousOptions
				common.OptionMapRWMutex.Unlock()
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				initCol()
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Option{}, &SystemTask{}))
			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("database version: %s", version)
			t.Run("scheduling", testChannelScheduling)
			rules := `[{"name":"session","model_regex":[".*"],"key_sources":[{"type":"request_header","key":"X-Session"}],"ttl_seconds":0,"skip_retry_on_failure":false,"include_using_group":false,"param_override_template":{"temperature":0},"future_field":{"enabled":false}}]`
			require.NoError(t, UpdateRequestPolicyOptions(map[string]string{"RetryTimes": "2", "channel_affinity_setting.rules": rules}))
			assert.Equal(t, 2, CurrentRequestPolicy().RetryTimes)
			assert.Equal(t, 2, common.RetryTimes, "the runtime global follows the same write")
			require.NoError(t, UpdateOption("AutomaticRetryStatusCodes", "429,500-503"))
			assert.Equal(t, "429,500-503", CurrentRequestPolicy().Options["AutomaticRetryStatusCodes"])
			assert.Equal(t, "429,500-503", operation_setting.AutomaticRetryStatusCodesToString())
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"request_policy_setting.mode": "off"}), "the removed mode switch is not a policy option")
			assert.False(t, CurrentRequestPolicy().Affinity.Rules[0].SkipRetryOnFailure)
			assert.Equal(t, rules, CurrentRequestPolicy().Options["channel_affinity_setting.rules"])
			LoadOptionsFromDatabase()
			LoadOptionsFromDatabase()
			assert.Equal(t, rules, CurrentRequestPolicy().Options["channel_affinity_setting.rules"], "legacy rule JSON survives reloads without dropping extension fields")
			require.NoError(t, UpdateRequestPolicyOptions(map[string]string{"channel_affinity_setting.session_mode": "strict"}))
			LoadOptionsFromDatabase()
			LoadOptionsFromDatabase()
			assert.Equal(t, "strict", CurrentRequestPolicy().Affinity.SessionMode)
			assert.Equal(t, rules, CurrentRequestPolicy().Options["channel_affinity_setting.rules"], "a global mode never rewrites rule fields")
			snapshot := CurrentRequestPolicy()
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"channel_affinity_setting.session_mode": "unknown"}))
			assert.Same(t, snapshot, CurrentRequestPolicy())
			for _, value := range []string{"-1", "1.5", "bad", strconv.Itoa(math.MaxInt)} {
				assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"RetryTimes": value}))
				assert.Same(t, snapshot, CurrentRequestPolicy())
			}
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"channel_affinity_setting.rules": "[", "RetryTimes": "8"}))
			assert.Same(t, snapshot, CurrentRequestPolicy())
			var option Option
			require.NoError(t, db.Where(map[string]any{"key": "RetryTimes"}).First(&option).Error)
			assert.Equal(t, "2", option.Value)
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("policy_fail", func(tx *gorm.DB) {
				if tx.Statement.Table == "policy_test_options" {
					tx.AddError(errors.New("save rejected"))
				}
			}))
			assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"RetryTimes": "8", "channel_affinity_setting.session_mode": "off"}))
			assert.Same(t, snapshot, CurrentRequestPolicy())
			require.NoError(t, db.Callback().Update().Remove("policy_fail"))
			option = Option{}
			require.NoError(t, db.Where(map[string]any{"key": "RetryTimes"}).First(&option).Error)
			assert.Equal(t, "2", option.Value)
			LoadOptionsFromDatabase()
			assert.Equal(t, "strict", CurrentRequestPolicy().Affinity.SessionMode, "a failed save keeps the persisted global mode")
		})
	}
}

func testChannelScheduling(t *testing.T) {
	oldCache := common.MemoryCacheEnabled
	oldChannels, oldGroups, oldConfigs := channelsIDM, group2model2channels, channel2advancedCustomConfig
	oldAliases := taskAliasViewPtr.Load()
	oldObservations := maps.Clone(channelObservations.byID)
	require.NoError(t, DB.AutoMigrate(&Channel{}, &Ability{}))
	t.Cleanup(func() {
		channelSyncLock.Lock()
		channelsIDM, group2model2channels, channel2advancedCustomConfig = oldChannels, oldGroups, oldConfigs
		channelSyncLock.Unlock()
		taskAliasViewPtr.Store(oldAliases)
		channelObservations.Lock()
		channelObservations.byID = oldObservations
		channelObservations.Unlock()
		require.NoError(t, UpdateRequestPolicyOptions(map[string]string{"ChannelSchedule": requestPolicyDefaults["ChannelSchedule"]}))
		require.NoError(t, DB.Migrator().DropTable(&Ability{}, &Channel{}))
		common.MemoryCacheEnabled = oldCache
	})
	high, low := int64(10), int64(1)
	channels := []Channel{
		{Id: 101, Key: "alpha", Models: "chat", Group: "default", Priority: &high},
		{Id: 102, Key: "beta", Models: "chat", Group: "default", Priority: &high},
		{Id: 103, Key: "standby", Models: "chat", Group: "default", Priority: &low},
		{Id: 104, Key: "other", Models: "video", Group: "default", Priority: &high},
		{Id: 105, Key: "restricted", Models: "chat", Group: "private", Priority: &high},
	}
	for i := range channels {
		ch := &channels[i]
		ch.Status = common.ChannelStatusEnabled
		require.NoError(t, DB.Create(ch).Error)
		require.NoError(t, DB.Create(&Ability{Group: ch.Group, Model: ch.Models, ChannelId: ch.Id, Enabled: true, Priority: ch.Priority}).Error)
	}
	common.MemoryCacheEnabled = true
	InitChannelCache()
	now := time.Now().Unix()
	ObserveChannelUsage(&channels[0], "paid", []QuotaWindow{{Remaining: 89, ResetAt: now + 7200}, {Remaining: 20, ResetAt: now + 8400}})
	ObserveChannelUsage(&channels[1], "free", []QuotaWindow{{Remaining: 60, ResetAt: now + 10800}, {Remaining: 100, ResetAt: now + 60}})
	const hints = `"preferred_id":101,"channels":[{"channel_id":105},{"channel_id":104},{"channel_id":103},{"channel_id":102,"cost":0,"expires_at":4102444800},{"channel_id":101,"cost":2,"expires_at":4102444700}]`
	for _, tc := range []struct {
		strategy string
		first    int
	}{
		{"preferred", 101}, {"drain", 102}, {"balance", 102}, {"reset", 101},
		{"expiry", 101}, {"free", 102}, {"cost", 102},
	} {
		raw := `{"strategy":"` + tc.strategy + `",` + hints + `}`
		require.NoError(t, UpdateRequestPolicyOptions(map[string]string{"ChannelSchedule": raw}))
		require.NoError(t, LoadOptionsFromDatabase())
		require.Equal(t, raw, CurrentRequestPolicy().Options["ChannelSchedule"])
		for _, cached := range []bool{true, false} {
			common.MemoryCacheEnabled = cached
			ch, err := GetRandomSatisfiedChannel("default", "chat", 0, nil)
			require.NoError(t, err)
			require.NotNil(t, ch)
			assert.Equal(t, tc.first, ch.Id, "%s cached=%t", tc.strategy, cached)
			filter := dto.ChannelFilter{Kind: dto.FilterFailedRelayKey, FailedRelayKey: RelayCredential(ch.Id, ch.GetBaseURL(), ch.Key)}
			retry, err := GetRandomSatisfiedChannel("default", "chat", 0, []dto.ChannelFilter{filter})
			require.NoError(t, err)
			require.NotNil(t, retry)
			assert.Equal(t, 203-tc.first, retry.Id)
			standby, err := GetRandomSatisfiedChannel("default", "chat", 1, nil)
			require.NoError(t, err)
			require.NotNil(t, standby)
			assert.Equal(t, 103, standby.Id)
		}
	}
	previous := CurrentRequestPolicy()
	for _, raw := range []string{`null`, `{"strategy":"typo"}`, `{"strategy":"preferred"}`,
		`{"strategy":"drain","channels":[{"channel_id":1},{"channel_id":1}]}`,
		`{"strategy":"balance","channels":[{"channel_id":1,"remaining":12}]}`,
		`{"strategy":"cost","channels":[{"channel_id":1,"cost":-2}]}`} {
		assert.Error(t, UpdateRequestPolicyOptions(map[string]string{"ChannelSchedule": raw}))
		assert.Same(t, previous, CurrentRequestPolicy())
	}
}

func TestScheduleUsesFreshObservationsOnlyAndKeepsNativeTies(t *testing.T) {
	old := requestPolicySnapshot.Load()
	oldObservations := maps.Clone(channelObservations.byID)
	t.Cleanup(func() {
		requestPolicySnapshot.Store(old)
		channelObservations.Lock()
		channelObservations.byID = oldObservations
		channelObservations.Unlock()
	})
	a := &Channel{Id: 2001, Key: "original"}
	b := &Channel{Id: 2002, Key: "other"}
	pool := []*Channel{a, b}
	identity := func(ch *Channel) *Channel { return ch }
	observed := []QuotaWindow{{Remaining: 90, ResetAt: time.Now().Unix() + 60}}
	ObserveChannelUsage(a, "free", observed)
	config, err := BuildRequestPolicy(map[string]string{"ChannelSchedule": `{"strategy":"balance","channels":[{"channel_id":2001,"remaining":15,"reset_at":4102444800},{"channel_id":2002,"remaining":45,"reset_at":4102444800}]}`})
	require.NoError(t, err)
	requestPolicySnapshot.Store(config)
	assert.Equal(t, []*Channel{a}, scheduledChannels(pool, identity))
	a.Key = "rotated"
	assert.Equal(t, []*Channel{b}, scheduledChannels(pool, identity))
	ObserveChannelUsage(a, "free", []QuotaWindow{{Remaining: 45}})
	assert.Equal(t, pool, scheduledChannels(pool, identity))
	ObserveChannelUsage(a, "free", []QuotaWindow{{Remaining: 99, ResetAt: 1}})
	assert.Equal(t, []*Channel{b}, scheduledChannels(pool, identity))
	ObserveChannelUsage(a, "free", observed)
	channelObservations.Lock()
	stale := channelObservations.byID[a.Id]
	stale.validUntil = time.Now().Unix() - 1
	channelObservations.byID[a.Id] = stale
	channelObservations.Unlock()
	assert.Equal(t, []*Channel{b}, scheduledChannels(pool, identity))
	for _, strategy := range []string{"default", "expiry", "reset", "cost"} {
		config, err = BuildRequestPolicy(map[string]string{"ChannelSchedule": `{"strategy":"` + strategy + `","channels":[{"channel_id":2001,"expires_at":1,"reset_at":1}]}`})
		require.NoError(t, err)
		requestPolicySnapshot.Store(config)
		assert.Equal(t, pool, scheduledChannels(pool, identity), strategy)
	}
}
