package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexUsageReadOnly(t *testing.T) {
	t.Setenv("TEST_CHANNEL_SQL_DSN", "")
	setupChannelCreateTest(t)
	var status atomic.Int32
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/backend-api/wham/usage", r.URL.Path)
		assert.Equal(t, "example", r.Header.Get("ChatGPT-Account-Id"))
		assert.Equal(t, fmt.Sprintf("Bearer fake-%d", status.Load()), r.Header.Get("Authorization"))
		if status.Load() != 200 {
			w.Header().Set("Retry-After", "75")
			w.WriteHeader(int(status.Load()))
			fmt.Fprint(w, `{"error":{"message":"private upstream details"},"headers":{"private":"data"}}`)
			return
		}
		fmt.Fprint(w, `{"plan_type":"prolite","account_id":"example","headers":{"private":"data"},"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":0},"secondary_window":{"limit_window_seconds":604800,"used_percent":100}}}`)
	}))
	defer srv.Close()
	for _, code := range []int{200, 401, 403, 429, 503} {
		status.Store(int32(code))
		ch := model.Channel{Type: constant.ChannelTypeCodex, Name: "demo", Status: common.ChannelStatusEnabled, BaseURL: &srv.URL, Key: fmt.Sprintf(`{"access_token":"fake-%d","account_id":"example"}`, code)}
		require.NoError(t, model.DB.Create(&ch).Error)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(ch.Id)}}
		c.Request = httptest.NewRequest(http.MethodGet, "/codex/usage", nil)
		GetCodexChannelUsage(c)
		require.Equal(t, 200, w.Code)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotContains(t, w.Body.String(), "private")
		assert.NotContains(t, w.Body.String(), "fake")
		var payload struct {
			Success bool           `json:"success"`
			Status  int            `json:"upstream_status"`
			Checked int64          `json:"checked_at"`
			Retry   int            `json:"retry_after"`
			Data    map[string]any `json:"data"`
		}
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &payload))
		assert.Equal(t, code, payload.Status)
		assert.Equal(t, code == 200, payload.Success)
		if code == 200 {
			assert.Positive(t, payload.Checked)
			assert.Contains(t, payload.Data, "rate_limit")
			assert.Contains(t, w.Body.String(), `"used_percent":0`)
		} else {
			assert.Zero(t, payload.Checked)
			assert.Nil(t, payload.Data)
			assert.Equal(t, 75, payload.Retry)
			// An independent browser session still observes the same backoff.
			second := httptest.NewRecorder()
			reload, _ := gin.CreateTestContext(second)
			reload.Params = c.Params
			reload.Request = httptest.NewRequest(http.MethodGet, "/codex/usage", nil)
			GetCodexChannelUsage(reload)
			require.NoError(t, common.Unmarshal(second.Body.Bytes(), &payload))
			assert.Equal(t, code, payload.Status)
			assert.Positive(t, payload.Retry)
		}
		saved, err := model.GetChannelById(ch.Id, true)
		require.NoError(t, err)
		assert.Equal(t, ch.Key, saved.Key)
	}
	assert.Equal(t, int32(5), calls.Load())
}
