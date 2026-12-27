package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelayOssHookAttemptFailureAndStreamSummary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() {
		common.AutomaticDisableChannelEnabled = prevAutoDisable
	})

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	start := time.Now().UTC().Add(-time.Second)
	trace := common.InitOssLogTrace(c, start)
	hook := newRelayOssHook(c, types.RelayFormatOpenAI)

	autoBan := 1
	tag := "vendor-alpha"
	ch := &model.Channel{
		Id:      41,
		Name:    "alpha-openai",
		Type:    constant.ChannelTypeOpenAI,
		Group:   "default",
		Tag:     &tag,
		AutoBan: &autoBan,
		ChannelInfo: model.ChannelInfo{
			IsMultiKey: true,
		},
	}
	common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, 1)

	relayInfo := &relaycommon.RelayInfo{
		IsStream:               true,
		StartTime:              start,
		FirstResponseTime:      start.Add(150 * time.Millisecond),
		UsingGroup:             "vip",
		OriginModelName:        "gpt-4o",
		RelayFormat:            types.RelayFormatOpenAI,
		RequestConversionChain: []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         ch.Id,
			ChannelType:       ch.Type,
			UpstreamModelName: "claude-sonnet-4",
			IsModelMapped:     true,
		},
		ResponseModel: &relaycommon.ResponseModel{
			RequestedModel: "gpt-4o",
			UpstreamModel:  "claude-sonnet-4",
			ReturnedModel:  "claude-haiku-3",
		},
		StreamStatus: relaycommon.NewStreamStatus(),
	}
	relayInfo.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, errors.New("stream read timeout"))
	relayInfo.StreamStatus.MarkFailed("server_error", "upstream_error", http.StatusBadGateway)

	attempt := hook.beginAttempt(c, relayInfo, ch)
	targetURL, err := url.Parse("https://api.alpha.example.com/v1/messages?key=secret")
	require.NoError(t, err)
	common.RecordOssUpstreamOrigin(c, targetURL)
	common.RecordOssUpstreamResponse(c, targetURL, &http.Response{
		Proto:      "HTTP/2.0",
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"Request-Id": []string{"alpha-req-1"}},
	})

	authErr := types.NewOpenAIError(errors.New("invalid api key"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)
	attempt.finishFailure(c, relayInfo, authErr, service.PolicyDecision{
		Action: "retry",
		Reason: "retry_status_matched",
		Source: "global",
	})
	hook.finishRequest(c, relayInfo, nil)
	// Repeated finishRequest must be idempotent.
	hook.finishRequest(c, relayInfo, authErr)

	snap := trace.Snapshot()
	require.Len(t, snap.Attempts, 1)
	assert.Equal(t, "vendor-alpha", snap.Attempts[0].ChannelTag)
	assert.Equal(t, "https://api.alpha.example.com", snap.Attempts[0].UpstreamOrigin)
	assert.Equal(t, "key_disable_requested", snap.Attempts[0].HealthAction)
	assert.Equal(t, "failure", snap.Attempts[0].Outcome)
	assert.Equal(t, "upstream", snap.Attempts[0].ErrorSource)
	assert.Equal(t, http.StatusUnauthorized, snap.Attempts[0].UpstreamHTTPStatus)
	assert.Equal(t, "alpha-req-1", snap.Attempts[0].UpstreamRequestID)
	assert.True(t, snap.Attempts[0].ModelMismatch)

	assert.True(t, snap.HasSummary)
	assert.Equal(t, "failure", snap.Summary.Outcome)
	assert.Equal(t, "upstream", snap.Summary.ErrorSource)
	assert.Equal(t, "server_error", snap.Summary.ErrorCode)
	assert.Equal(t, []string{"openai", "claude"}, snap.Summary.ConversionChain)
	assert.True(t, snap.Summary.ModelMismatch)
	require.NotNil(t, snap.Summary.StreamStatus)
	assert.Equal(t, "error", snap.Summary.StreamStatus.Status)
	assert.Equal(t, "timeout", snap.Summary.StreamStatus.EndReason)
	assert.Equal(t, "failed", snap.Summary.StreamStatus.ResponseStatus)
}

func TestRelayOssHookAutoClosesAbortedAttemptAndNoOpsWhenDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("aborted attempt is closed automatically on finishRequest", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		trace := common.InitOssLogTrace(c, time.Now().UTC())
		hook := newRelayOssHook(c, types.RelayFormatOpenAI)
		tag := "vendor-beta"
		ch := &model.Channel{Id: 9, Name: "beta-1", Type: constant.ChannelTypeOpenAI, Tag: &tag}
		relayInfo := &relaycommon.RelayInfo{OriginModelName: "gpt-4o"}

		_ = hook.beginAttempt(c, relayInfo, ch)
		abortErr := types.NewErrorWithStatusCode(errors.New("request body too large"), types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		hook.finishRequest(c, relayInfo, abortErr)

		snap := trace.Snapshot()
		require.Len(t, snap.Attempts, 1)
		assert.Equal(t, "stop", snap.Attempts[0].Decision)
		assert.Equal(t, "attempt_aborted", snap.Attempts[0].DecisionReason)
		assert.Equal(t, http.StatusRequestEntityTooLarge, snap.Attempts[0].StatusCode)
		assert.False(t, trace.HasActiveAttempt())
	})

	t.Run("disabled oss trace is a safe no-op", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		hook := newRelayOssHook(c, types.RelayFormatOpenAI)
		attempt := hook.beginAttempt(c, nil, &model.Channel{Id: 1})
		attempt.finishSuccess(c, nil)
		hook.finishRequest(c, nil, nil)
		assert.Nil(t, common.GetOssLogTrace(c))
	})
}

func TestRelayOssHookFirstAttemptHydratesChannelMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("hydrates tag, group, priority, weight and multi-key from channel cache on first attempt", func(t *testing.T) {
		prevCacheEnabled := common.MemoryCacheEnabled
		prevAutoDisable := common.AutomaticDisableChannelEnabled
		common.MemoryCacheEnabled = true
		common.AutomaticDisableChannelEnabled = true
		t.Cleanup(func() {
			common.MemoryCacheEnabled = prevCacheEnabled
			common.AutomaticDisableChannelEnabled = prevAutoDisable
		})

		const testChannelID = 94101
		tag := "openrouter-prod"
		priority := int64(25)
		weight := uint(10)
		autoBan := 1
		model.CacheUpdateChannel(&model.Channel{
			Id:       testChannelID,
			Name:     "OpenRouter - 生产",
			Type:     constant.ChannelTypeOpenRouter,
			Group:    "svip,default",
			Tag:      &tag,
			Priority: &priority,
			Weight:   &weight,
			AutoBan:  &autoBan,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey: true,
			},
		})

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		common.SetContextKey(c, constant.ContextKeyChannelId, testChannelID)
		common.SetContextKey(c, constant.ContextKeyChannelName, "OpenRouter - 生产")
		common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenRouter)
		common.SetContextKey(c, constant.ContextKeyChannelAutoBan, true)
		common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)
		common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, 3)

		trace := common.InitOssLogTrace(c, time.Now().UTC())
		hook := newRelayOssHook(c, types.RelayFormatOpenAI)
		relayInfo := &relaycommon.RelayInfo{
			UsingGroup:      "svip",
			OriginModelName: "google/gemini-3.1-pro-preview",
		}

		// 首跳时 relayInfo.ChannelMeta 为 nil，getChannel 返回仅含 Id/Type/Name/AutoBan 的精简 Channel。
		ch, chErr := getChannel(c, relayInfo, nil)
		require.Nil(t, chErr)
		require.NotNil(t, ch)
		assert.Nil(t, ch.Tag)
		assert.Empty(t, ch.Group)

		attempt := hook.beginAttempt(c, relayInfo, ch)
		authErr := types.NewOpenAIError(errors.New("invalid key"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)
		attempt.finishFailure(c, relayInfo, authErr, service.PolicyDecision{
			Action: "stop",
			Reason: "non_retryable",
			Source: "global",
		})

		snap := trace.Snapshot()
		require.Len(t, snap.Attempts, 1)
		got := snap.Attempts[0]
		assert.Equal(t, testChannelID, got.ChannelID)
		assert.Equal(t, "OpenRouter - 生产", got.ChannelName)
		assert.Equal(t, "openrouter-prod", got.ChannelTag)
		assert.Equal(t, "svip,default", got.ChannelGroup)
		assert.Equal(t, int64(25), got.ChannelPriority)
		assert.Equal(t, 10, got.ChannelWeight)
		assert.True(t, got.IsMultiKey)
		require.NotNil(t, got.MultiKeyIndex)
		assert.Equal(t, 3, *got.MultiKeyIndex)
		assert.Equal(t, "key_disable_requested", got.HealthAction)
	})

	t.Run("falls back safely to context multi-key flags when cache and DB are unavailable", func(t *testing.T) {
		prevCacheEnabled := common.MemoryCacheEnabled
		prevAutoDisable := common.AutomaticDisableChannelEnabled
		prevDB := model.DB
		common.MemoryCacheEnabled = false
		common.AutomaticDisableChannelEnabled = true
		model.DB = nil
		t.Cleanup(func() {
			common.MemoryCacheEnabled = prevCacheEnabled
			common.AutomaticDisableChannelEnabled = prevAutoDisable
			model.DB = prevDB
		})

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		common.SetContextKey(c, constant.ContextKeyChannelId, 94102)
		common.SetContextKey(c, constant.ContextKeyChannelName, "fallback-channel")
		common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
		common.SetContextKey(c, constant.ContextKeyChannelAutoBan, true)
		common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)
		common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, 2)

		trace := common.InitOssLogTrace(c, time.Now().UTC())
		hook := newRelayOssHook(c, types.RelayFormatOpenAI)
		relayInfo := &relaycommon.RelayInfo{UsingGroup: "default", OriginModelName: "gpt-4o"}

		ch, chErr := getChannel(c, relayInfo, nil)
		require.Nil(t, chErr)

		attempt := hook.beginAttempt(c, relayInfo, ch)
		authErr := types.NewOpenAIError(errors.New("invalid key"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)
		attempt.finishFailure(c, relayInfo, authErr, service.PolicyDecision{Action: "stop", Reason: "non_retryable", Source: "global"})

		snap := trace.Snapshot()
		require.Len(t, snap.Attempts, 1)
		assert.True(t, snap.Attempts[0].IsMultiKey)
		require.NotNil(t, snap.Attempts[0].MultiKeyIndex)
		assert.Equal(t, 2, *snap.Attempts[0].MultiKeyIndex)
		assert.Equal(t, "key_disable_requested", snap.Attempts[0].HealthAction)
	})
}
