package middleware

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestKeyProxyFollowsSelectedKeyOnRetry(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	channel := &model.Channel{Id: 101, Type: 1, Key: "first\nsecond", ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
	channel.SetSetting(dto.ChannelSettings{Proxy: "http://default.example:8080"})
	require.NoError(t, channel.SetKeyProxy(0, channel.KeyProxyRef("first"), "direct"))
	check := func(key, proxy string) {
		t.Helper()
		require.Nil(t, SetupContextForSelectedChannel(c, channel, "test-model"))
		require.Equal(t, key, common.GetContextKeyString(c, constant.ContextKeyChannelKey))
		value, ok := common.GetContextKey(c, constant.ContextKeyChannelSetting)
		require.True(t, ok)
		require.Equal(t, proxy, value.(dto.ChannelSettings).Proxy)
	}
	channel.ChannelInfo.MultiKeyStatusList = map[int]int{1: 2}
	check("first", "direct")
	channel.ChannelInfo.MultiKeyStatusList = map[int]int{0: 2}
	check("second", "http://default.example:8080")
	require.Equal(t, "http://default.example:8080", channel.GetSetting().Proxy)
}
