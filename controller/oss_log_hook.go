package controller

import (
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// relayOssHook 封装 Relay 主链路中的 OSS 结构化分析观测采集逻辑，
// 将扩展代码独立隔离在本文件中，使 controller/relay.go 仅保留极简的单行钩子调用以降低与主仓同步时的合并冲突。
// 未启用 OSS 日志时 trace 为 nil，所有方法均为空操作且无堆分配。
type relayOssHook struct {
	trace       *common.OssLogTrace
	relayFormat types.RelayFormat
	lastAttempt relayOssAttempt
	finished    bool
}

type relayOssAttempt struct {
	trace              *common.OssLogTrace
	channel            *model.Channel
	isMultiKey         bool
	startedAt          time.Time
	hadFirstRespBefore bool
}

func newRelayOssHook(c *gin.Context, relayFormat types.RelayFormat) relayOssHook {
	return relayOssHook{
		trace:       common.GetOssLogTrace(c),
		relayFormat: relayFormat,
	}
}

func (h *relayOssHook) beginAttempt(c *gin.Context, relayInfo *relaycommon.RelayInfo, channel *model.Channel) relayOssAttempt {
	if h == nil || h.trace == nil || channel == nil {
		return relayOssAttempt{}
	}
	// 首跳时 controller/relay.go 的 getChannel 仅从 gin.Context 构造包含 Id/Type/Name/AutoBan 的精简 Channel，
	// 缺少 Tag、Group、Priority、Weight 与 ChannelInfo；按渠道 ID 从缓存补全完整元数据以保证首跳与重试口径一致。
	resolvedChannel := channel
	if channel.Id > 0 && channel.Tag == nil && channel.Group == "" && channel.Priority == nil && channel.Weight == nil {
		if common.MemoryCacheEnabled || model.DB != nil {
			if full, err := model.CacheGetChannel(channel.Id); err == nil && full != nil {
				resolvedChannel = full
			}
		}
	}
	attemptStart := time.Now().UTC()
	hadFirstRespBefore := relayInfo != nil && relayInfo.HasSendResponse()
	isMultiKey := resolvedChannel.ChannelInfo.IsMultiKey || common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey)
	var multiKeyIndex *int
	if isMultiKey {
		idx := common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
		multiKeyIndex = &idx
	}
	var usingGroup string
	if relayInfo != nil {
		usingGroup = relayInfo.UsingGroup
	}
	h.trace.BeginAttempt(common.OssLogAttempt{
		ChannelID:       resolvedChannel.Id,
		ChannelName:     resolvedChannel.Name,
		ChannelTag:      resolvedChannel.GetTag(),
		ChannelType:     resolvedChannel.Type,
		ChannelTypeName: constant.GetChannelTypeName(resolvedChannel.Type),
		ChannelGroup:    resolvedChannel.Group,
		ChannelPriority: resolvedChannel.GetPriority(),
		ChannelWeight:   resolvedChannel.GetWeight(),
		UsingGroup:      usingGroup,
		IsMultiKey:      isMultiKey,
		MultiKeyIndex:   multiKeyIndex,
		UpstreamModel:   relayInfo.GetUpstreamModelName(),
	}, attemptStart)
	attempt := relayOssAttempt{
		trace:              h.trace,
		channel:            resolvedChannel,
		isMultiKey:         isMultiKey,
		startedAt:          attemptStart,
		hadFirstRespBefore: hadFirstRespBefore,
	}
	h.lastAttempt = attempt
	return attempt
}

func (a relayOssAttempt) attemptTTFTMs(relayInfo *relaycommon.RelayInfo) *int64 {
	if relayInfo == nil || !relayInfo.IsStream || a.hadFirstRespBefore || !relayInfo.HasSendResponse() {
		return nil
	}
	if relayInfo.FirstResponseTime.Before(a.startedAt) {
		return nil
	}
	ms := relayInfo.FirstResponseTime.Sub(a.startedAt).Milliseconds()
	return &ms
}

func (a relayOssAttempt) finishSuccess(c *gin.Context, relayInfo *relaycommon.RelayInfo) {
	if a.trace == nil {
		return
	}
	attemptOutcome := string(perfmetrics.ClassifyRelayOutcome(c.Request.Context(), relayInfo, nil))
	decisionAction, decisionReason, decisionSource := "success", "request_completed", "upstream"
	var errSource, errCode, errType, errMessage string
	if attemptOutcome == string(perfmetrics.OutcomeFailure) {
		decisionAction, decisionReason, decisionSource = "stop", "stream_not_successful", "system"
		if relayInfo != nil && relayInfo.StreamStatus != nil {
			snap := relayInfo.StreamStatus.OutcomeSnapshot()
			errSource = "upstream"
			errCode = snap.ErrorCode
			errType = snap.ErrorType
			if relayInfo.StreamStatus.EndError != nil {
				errMessage = common.PublicError(relayInfo.StreamStatus.EndError).Error()
			}
		}
	}
	var responseModel string
	var modelMismatch bool
	if relayInfo != nil && relayInfo.ResponseModel != nil {
		responseModel = relayInfo.ResponseModel.ReturnedModel
		modelMismatch = relayInfo.ResponseModel.Mismatch()
	}
	statusCode := c.Writer.Status()
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	a.trace.FinishAttempt(common.OssLogAttemptOutcome{
		FinishedAt:         time.Now().UTC(),
		TtftMs:             a.attemptTTFTMs(relayInfo),
		UpstreamModel:      relayInfo.GetUpstreamModelName(),
		ResponseModel:      responseModel,
		ModelMismatch:      modelMismatch,
		FinalRequestFormat: string(relayInfo.GetFinalRequestRelayFormat()),
		StatusCode:         statusCode,
		Outcome:            attemptOutcome,
		ErrorSource:        errSource,
		ErrorCode:          errCode,
		ErrorType:          errType,
		ErrorMessage:       errMessage,
		Decision:           decisionAction,
		DecisionReason:     decisionReason,
		DecisionSource:     decisionSource,
		HealthAction:       "unchanged",
	})
}

func (a relayOssAttempt) finishFailure(c *gin.Context, relayInfo *relaycommon.RelayInfo, apiErr *types.NewAPIError, decision service.PolicyDecision) {
	if a.trace == nil || apiErr == nil {
		return
	}
	healthAction := "unchanged"
	if a.channel != nil && a.channel.GetAutoBan() && service.ShouldDisableChannel(apiErr) {
		if a.isMultiKey {
			healthAction = "key_disable_requested"
		} else {
			healthAction = "channel_disable_requested"
		}
	}
	var responseModel string
	var modelMismatch bool
	if relayInfo != nil && relayInfo.ResponseModel != nil {
		responseModel = relayInfo.ResponseModel.ReturnedModel
		modelMismatch = relayInfo.ResponseModel.Mismatch()
	}
	a.trace.FinishAttempt(common.OssLogAttemptOutcome{
		FinishedAt:         time.Now().UTC(),
		TtftMs:             a.attemptTTFTMs(relayInfo),
		UpstreamModel:      relayInfo.GetUpstreamModelName(),
		ResponseModel:      responseModel,
		ModelMismatch:      modelMismatch,
		FinalRequestFormat: string(relayInfo.GetFinalRequestRelayFormat()),
		StatusCode:         apiErr.StatusCode,
		Outcome:            string(perfmetrics.ClassifyRelayOutcome(c.Request.Context(), relayInfo, apiErr)),
		ErrorSource:        service.RelayErrorSource(apiErr),
		ErrorCode:          string(apiErr.GetErrorCode()),
		ErrorType:          string(apiErr.GetErrorType()),
		ErrorMessage:       common.PublicErrorText(apiErr.MaskSensitiveErrorWithStatusCode(common.UpstreamAddresses(c)...)),
		Decision:           decision.Action,
		DecisionReason:     decision.Reason,
		DecisionSource:     decision.Source,
		HealthAction:       healthAction,
	})
}

// finishRequest 在 Relay 退出前幂等地写入最终汇总；
// 若当前尝试因前置计费准备或请求体读取失败提前跳出循环，自动补齐其失败闭合记录。
func (h *relayOssHook) finishRequest(c *gin.Context, relayInfo *relaycommon.RelayInfo, apiErr *types.NewAPIError) {
	if h == nil || h.trace == nil || h.finished {
		return
	}
	h.finished = true

	if h.trace.HasActiveAttempt() && apiErr != nil {
		h.lastAttempt.finishFailure(c, relayInfo, apiErr, service.PolicyDecision{
			Action: "stop",
			Reason: "attempt_aborted",
			Source: "local",
		})
	}

	summary := common.OssLogSummary{
		RelayFormat: string(h.relayFormat),
	}
	if relayInfo != nil {
		summary.Outcome = string(perfmetrics.ClassifyRelayOutcome(c.Request.Context(), relayInfo, apiErr))
		summary.FinalRequestFormat = string(relayInfo.GetFinalRequestRelayFormat())
		if len(relayInfo.RequestConversionChain) > 0 {
			chain := make([]string, len(relayInfo.RequestConversionChain))
			for i, format := range relayInfo.RequestConversionChain {
				chain[i] = string(format)
			}
			summary.ConversionChain = chain
		}
		if relayInfo.HasChannelMeta() {
			summary.IsModelMapped = relayInfo.IsModelMapped
			summary.UpstreamModel = relayInfo.UpstreamModelName
		}
		if relayInfo.ResponseModel != nil {
			summary.ResponseModel = relayInfo.ResponseModel.ReturnedModel
			summary.ModelMismatch = relayInfo.ResponseModel.Mismatch()
		}
		summary.ReasoningEffort = relayInfo.ReasoningEffort
		if relayInfo.IsStream && relayInfo.HasSendResponse() {
			summary.FirstResponseTime = relayInfo.FirstResponseTime
		}
		if relayInfo.IsStream && relayInfo.StreamStatus != nil {
			ss := relayInfo.StreamStatus
			snap := ss.OutcomeSnapshot()
			streamStatus := "ok"
			if !ss.IsNormalEnd() || ss.HasErrors() || ss.ResponseFailed() {
				streamStatus = "error"
			}
			var endErr string
			if ss.EndError != nil {
				endErr = common.PublicError(ss.EndError).Error()
			}
			summary.StreamStatus = &common.OssLogStreamStatus{
				Status:           streamStatus,
				EndReason:        string(snap.EndReason),
				ResponseStatus:   string(snap.Response),
				IncompleteReason: snap.IncompleteReason,
				EndError:         endErr,
				ErrorCount:       ss.TotalErrorCount(),
			}
		}
	} else if apiErr != nil {
		summary.Outcome = string(perfmetrics.OutcomeFailure)
		if service.RelayErrorSource(apiErr) == "local" && apiErr.StatusCode >= http.StatusBadRequest && apiErr.StatusCode < http.StatusInternalServerError {
			summary.Outcome = string(perfmetrics.OutcomeIgnored)
		}
	}

	if apiErr != nil {
		summary.ErrorSource = service.RelayErrorSource(apiErr)
		summary.ErrorCode = string(apiErr.GetErrorCode())
		summary.ErrorType = string(apiErr.GetErrorType())
		summary.ErrorMessage = common.PublicErrorText(apiErr.MaskSensitiveErrorWithStatusCode(common.UpstreamAddresses(c)...))
	} else if relayInfo != nil && relayInfo.StreamStatus != nil && relayInfo.StreamStatus.ResponseFailed() {
		snap := relayInfo.StreamStatus.OutcomeSnapshot()
		summary.ErrorSource = "upstream"
		summary.ErrorCode = snap.ErrorCode
		summary.ErrorType = snap.ErrorType
		if relayInfo.StreamStatus.EndError != nil {
			summary.ErrorMessage = common.PublicError(relayInfo.StreamStatus.EndError).Error()
		}
	}

	h.trace.SetSummary(summary)
}
