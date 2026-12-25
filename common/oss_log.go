package common

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

const (
	ossLogKeyPrefix = "newapi_logs"

	// OssLogSchemaVersion 标识当前 OSS JSON 对象的结构化分析协议版本。
	// v2 完整保留 v1 的 16 个顶层字段，并新增 timing/result/upstream/usage/attempts/body_meta 分析区块。
	OssLogSchemaVersion = 2

	ossLogTimeFormat     = "2006-01-02T15:04:05.000Z"
	maxOssLogErrorRunes  = 1024
	maxOssLogAttemptsCap = 64
)

var upstreamRequestIDHeaderOrder = []string{
	RequestIdKey,
	"X-Request-Id",
	"Request-Id",
	"Anthropic-Request-Id",
	"X-Amzn-Requestid",
	"Apim-Request-Id",
	"X-Ms-Request-Id",
	"X-Tt-Logid",
	"X-Dashscope-Request-Id",
}

var ossUnsafeSegmentRegexp = regexp.MustCompile(`[^a-zA-Z0-9_\p{Han}\-.]`)

var currentOssLogBucket atomic.Pointer[string]

// ConfigureOssLogBucket 保存启动期配置的 OSS Bucket 名称，
// 作为日志落库与异步上传读取目标存储桶的并发安全单一真相源；传入空字符串可重置配置。
func ConfigureOssLogBucket(bucket string) {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		currentOssLogBucket.Store(nil)
		return
	}
	currentOssLogBucket.Store(&bucket)
}

// GetOssLogBucket 返回当前配置的 OSS Bucket 名称；未配置或已重置时返回空字符串。
func GetOssLogBucket() string {
	bucketPtr := currentOssLogBucket.Load()
	if bucketPtr == nil {
		return ""
	}
	return *bucketPtr
}

// SanitizeOssPathSegment 过滤 OSS 对象路径单段中的不安全字符，
// 仅保留字母、数字、下划线、中文、连字符和点号；若结果为 ""、"." 或 ".." 则返回 "_default"，
// 以防止路径穿越或生成非法对象键段。
func SanitizeOssPathSegment(s string) string {
	cleaned := ossUnsafeSegmentRegexp.ReplaceAllString(s, "")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "_default"
	}
	return cleaned
}

// BuildOssLogObjectKey 根据用户 ID、令牌 ID 与请求 ID 构造规范化的 OSS Object Key：
// newapi_logs/{YYYYMMDD}/{user_id}/{token_id}/{request_id}.json。
// 要求 requestId 至少包含 8 个字符；若清理后的日期段或 requestId 退化为 "_default" 则返回 false。
// 非正整数的 userId 或 tokenId（例如 Playground 无令牌请求 tokenId=0）统一规范为 0。
func BuildOssLogObjectKey(userId, tokenId int, requestId string) (string, bool) {
	requestIdRunes := []rune(requestId)
	if len(requestIdRunes) < 8 {
		return "", false
	}
	datePart := SanitizeOssPathSegment(string(requestIdRunes[:8]))
	safeRequestId := SanitizeOssPathSegment(requestId)
	if datePart == "_default" || safeRequestId == "_default" {
		return "", false
	}
	key := fmt.Sprintf(
		"%s/%s/%d/%d/%s.json",
		ossLogKeyPrefix,
		datePart,
		max(userId, 0),
		max(tokenId, 0),
		safeRequestId,
	)
	return key, true
}

// RecordOssLogTarget 为具备 OSS 记录资格的请求生成并绑定唯一的 OSS Object Key 与 URI（oss://{bucket}/{key}）。
// 若请求已在同一生命周期内的前次错误日志写入阶段绑定过 Key（渠道重试场景），直接复用既有 Key 以保证幂等。
// 当入参 userId 或 tokenId <= 0 时，回退读取 Gin 上下文中的 ContextKeyUserId / ContextKeyTokenId。
func RecordOssLogTarget(c *gin.Context, userId, tokenId int) (ossKey string, ossURI string, ok bool) {
	if c == nil || !GetContextKeyBool(c, constant.ContextKeyOssLogEligible) {
		return "", "", false
	}
	bucket := GetOssLogBucket()
	if bucket == "" {
		return "", "", false
	}
	// 渠道重试可能先调用 RecordErrorLog 再调用 RecordConsumeLog，复用首个 Key 保证日志 URI 与上传对象一致。
	if existingKey := GetContextKeyString(c, constant.ContextKeyOssLogKey); existingKey != "" {
		return existingKey, "oss://" + bucket + "/" + existingKey, true
	}
	if userId <= 0 {
		userId = GetContextKeyInt(c, constant.ContextKeyUserId)
	}
	if tokenId <= 0 {
		tokenId = GetContextKeyInt(c, constant.ContextKeyTokenId)
	}
	requestId := c.GetString(RequestIdKey)
	key, built := BuildOssLogObjectKey(userId, tokenId, requestId)
	if !built {
		return "", "", false
	}
	SetContextKey(c, constant.ContextKeyOssLogKey, key)
	return key, "oss://" + bucket + "/" + key, true
}

// OssLogTiming 记录端到端与上游单次尝试的耗时及吐字速度指标。
// 所有时间戳均为 UTC RFC3339 毫秒格式，耗时单位为毫秒；不可用/无首字时指针字段输出 null，避免污染均值统计。
type OssLogTiming struct {
	StartedAt          string   `json:"started_at"`
	FinishedAt         string   `json:"finished_at"`
	TotalDurationMs    int64    `json:"total_duration_ms"`
	UpstreamDurationMs int64    `json:"upstream_duration_ms"`
	TtftMs             *int64   `json:"ttft_ms"`
	AttemptTtftMs      *int64   `json:"attempt_ttft_ms"`
	GenerationMs       *int64   `json:"generation_ms"`
	OutputTps          *float64 `json:"output_tps"`
}

// OssLogStreamStatus 记录流式响应的协议终态与传输中断原因，用于识别 HTTP 200 后的隐性上游失败。
type OssLogStreamStatus struct {
	Status           string `json:"status"`
	EndReason        string `json:"end_reason"`
	ResponseStatus   string `json:"response_status"`
	IncompleteReason string `json:"incomplete_reason,omitempty"`
	EndError         string `json:"end_error,omitempty"`
	ErrorCount       int    `json:"error_count"`
}

// OssLogResult 记录请求级最终判定、错误归因与重试计数。
// Outcome 遵循 perfmetrics.ClassifyRelayOutcome 口径（"success" | "failure" | "ignored"）；
// ErrorSource 遵循 service.RelayErrorSource 口径（"upstream" | "transport" | "channel" | "local" | ""）。
type OssLogResult struct {
	Outcome           string              `json:"outcome"`
	HTTPStatus        int                 `json:"http_status"`
	AttemptCount      int                 `json:"attempt_count"`
	RetryCount        int                 `json:"retry_count"`
	ErrorSource       string              `json:"error_source"`
	ErrorCode         string              `json:"error_code"`
	ErrorType         string              `json:"error_type"`
	ErrorMessage      string              `json:"error_message"`
	AdminRejectReason string              `json:"admin_reject_reason,omitempty"`
	StreamStatus      *OssLogStreamStatus `json:"stream_status"`
}

// OssLogUpstream 记录最终命中上游渠道/供应商的完整维度画像与模型一致性核查结果。
// UpstreamOrigin 仅包含 scheme://host，不含路径、查询参数或凭证；MultiKeyIndex 在非多 Key 渠道时为 null。
type OssLogUpstream struct {
	ChannelID          int      `json:"channel_id"`
	ChannelName        string   `json:"channel_name"`
	ChannelTag         string   `json:"channel_tag"`
	ChannelType        int      `json:"channel_type"`
	ChannelTypeName    string   `json:"channel_type_name"`
	ChannelGroup       string   `json:"channel_group"`
	ChannelPriority    int64    `json:"channel_priority"`
	ChannelWeight      int      `json:"channel_weight"`
	UpstreamOrigin     string   `json:"upstream_origin"`
	UpstreamProtocol   string   `json:"upstream_protocol"`
	UpstreamHTTPStatus int      `json:"upstream_http_status"`
	UpstreamRequestID  string   `json:"upstream_request_id"`
	IsMultiKey         bool     `json:"is_multi_key"`
	MultiKeyIndex      *int     `json:"multi_key_index"`
	RelayFormat        string   `json:"relay_format"`
	FinalRequestFormat string   `json:"final_request_format"`
	ConversionChain    []string `json:"conversion_chain"`
	IsModelMapped      bool     `json:"is_model_mapped"`
	UpstreamModel      string   `json:"upstream_model"`
	ResponseModel      string   `json:"response_model"`
	ModelMismatch      bool     `json:"model_mismatch"`
	ReasoningEffort    string   `json:"reasoning_effort,omitempty"`
}

// OssLogUsage 记录结算期的 Token 细分、缓存命中、本地估算标记与计费快照。
// 数据直接源自消费日志参数与 LogOther 只读快照，不侵入主仓计费逻辑。
type OssLogUsage struct {
	PromptTokens           int     `json:"prompt_tokens"`
	CompletionTokens       int     `json:"completion_tokens"`
	TotalTokens            int     `json:"total_tokens"`
	CacheReadTokens        int     `json:"cache_read_tokens"`
	CacheCreationTokens    int     `json:"cache_creation_tokens"`
	CacheCreationTokens5m  int     `json:"cache_creation_tokens_5m,omitempty"`
	CacheCreationTokens1h  int     `json:"cache_creation_tokens_1h,omitempty"`
	CacheCreationTokens12h int     `json:"cache_creation_tokens_12h,omitempty"`
	ImageTokens            int     `json:"image_tokens,omitempty"`
	AudioTokens            int     `json:"audio_tokens,omitempty"`
	UsageSemantic          string  `json:"usage_semantic"`
	UsageBillingPath       string  `json:"usage_billing_path"`
	UpstreamUsageMissing   bool    `json:"upstream_usage_missing"`
	EmptyFailure           bool    `json:"empty_failure,omitempty"`
	LocalCountTokens       bool    `json:"local_count_tokens"`
	Quota                  int     `json:"quota"`
	BillingSource          string  `json:"billing_source"`
	BillingModel           string  `json:"billing_model"`
	ModelRatio             float64 `json:"model_ratio"`
	CompletionRatio        float64 `json:"completion_ratio"`
	GroupRatio             float64 `json:"group_ratio"`
	ModelPrice             float64 `json:"model_price"`
}

// OssLogAttempt 记录单次上游渠道转发尝试的完整独立观测，
// 避免渠道重试成功后覆盖前序故障渠道的延迟、状态码与失败原因。
type OssLogAttempt struct {
	Attempt            int    `json:"attempt"`
	ChannelID          int    `json:"channel_id"`
	ChannelName        string `json:"channel_name"`
	ChannelTag         string `json:"channel_tag"`
	ChannelType        int    `json:"channel_type"`
	ChannelTypeName    string `json:"channel_type_name"`
	ChannelGroup       string `json:"channel_group"`
	ChannelPriority    int64  `json:"channel_priority"`
	ChannelWeight      int    `json:"channel_weight"`
	UsingGroup         string `json:"using_group"`
	IsMultiKey         bool   `json:"is_multi_key"`
	MultiKeyIndex      *int   `json:"multi_key_index"`
	UpstreamOrigin     string `json:"upstream_origin"`
	UpstreamProtocol   string `json:"upstream_protocol"`
	UpstreamModel      string `json:"upstream_model"`
	ResponseModel      string `json:"response_model"`
	ModelMismatch      bool   `json:"model_mismatch"`
	UpstreamRequestID  string `json:"upstream_request_id"`
	FinalRequestFormat string `json:"final_request_format"`
	StartedAt          string `json:"started_at"`
	FinishedAt         string `json:"finished_at"`
	DurationMs         int64  `json:"duration_ms"`
	TtftMs             *int64 `json:"ttft_ms"`
	UpstreamHTTPStatus int    `json:"upstream_http_status"`
	StatusCode         int    `json:"status_code"`
	Outcome            string `json:"outcome"`
	ErrorSource        string `json:"error_source"`
	ErrorCode          string `json:"error_code"`
	ErrorType          string `json:"error_type"`
	ErrorMessage       string `json:"error_message"`
	Decision           string `json:"decision"`
	DecisionReason     string `json:"decision_reason"`
	DecisionSource     string `json:"decision_source"`
	HealthAction       string `json:"health_action"`

	startedAtTime  time.Time
	finishedAtTime time.Time
}

// OssLogAttemptOutcome 汇总单次渠道尝试结束时由转发层写入的结果与路由决策。
type OssLogAttemptOutcome struct {
	FinishedAt         time.Time
	TtftMs             *int64
	UpstreamModel      string
	ResponseModel      string
	ModelMismatch      bool
	FinalRequestFormat string
	StatusCode         int
	Outcome            string
	ErrorSource        string
	ErrorCode          string
	ErrorType          string
	ErrorMessage       string
	Decision           string
	DecisionReason     string
	DecisionSource     string
	HealthAction       string
}

// OssLogSummary 汇总请求离开转发层时的最终结果与上游状态快照。
type OssLogSummary struct {
	Outcome            string
	ErrorSource        string
	ErrorCode          string
	ErrorType          string
	ErrorMessage       string
	StreamStatus       *OssLogStreamStatus
	RelayFormat        string
	FinalRequestFormat string
	ConversionChain    []string
	IsModelMapped      bool
	UpstreamModel      string
	ResponseModel      string
	ModelMismatch      bool
	ReasoningEffort    string
	FirstResponseTime  time.Time
}

// OssLogBodyMeta 记录请求与响应体的真实字节数、是否触发 32 MiB 截断及写出次数。
type OssLogBodyMeta struct {
	RequestBytes        int64  `json:"request_bytes"`
	ResponseBytes       int64  `json:"response_bytes"`
	RequestTruncated    bool   `json:"request_truncated"`
	ResponseTruncated   bool   `json:"response_truncated"`
	ResponseWriteCount  int    `json:"response_write_count"`
	ResponseContentType string `json:"response_content_type"`
}

// OssLogTraceSnapshot 是 OssLogTrace 的并发安全只读拷贝，供 OssLogger 同步序列化为 JSON。
type OssLogTraceSnapshot struct {
	StartedAt         time.Time
	FirstResponseTime time.Time
	HasSummary        bool
	HasUsage          bool
	Summary           OssLogSummary
	Usage             OssLogUsage
	Attempts          []OssLogAttempt
	LastAttemptStart  time.Time
	LastAttemptEnd    time.Time
	LastAttemptTTFTMs *int64
}

// OssLogTrace 在单次符合条件的 HTTP 请求生命周期内收集全链路观测指标。
// 内部使用互斥锁保护，确保流式回调、上游请求与最终序列化并发安全。
type OssLogTrace struct {
	mu                sync.Mutex
	startedAt         time.Time
	firstResponseTime time.Time
	hasSummary        bool
	hasUsage          bool
	summary           OssLogSummary
	usage             OssLogUsage
	attempts          []OssLogAttempt
	activeAttemptIdx  int
}

// InitOssLogTrace 为当前请求初始化并绑定 OssLogTrace；若已存在则直接返回现有实例。
func InitOssLogTrace(c *gin.Context, startedAt time.Time) *OssLogTrace {
	if c == nil {
		return nil
	}
	if existing := GetOssLogTrace(c); existing != nil {
		return existing
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	} else {
		startedAt = startedAt.UTC()
	}
	trace := &OssLogTrace{
		startedAt:        startedAt,
		activeAttemptIdx: -1,
	}
	SetContextKey(c, constant.ContextKeyOssLogTrace, trace)
	return trace
}

// GetOssLogTrace 返回当前请求绑定的 OssLogTrace；未启用 OSS 或非目标路由时返回 nil。
func GetOssLogTrace(c *gin.Context) *OssLogTrace {
	if c == nil {
		return nil
	}
	trace, ok := GetContextKeyType[*OssLogTrace](c, constant.ContextKeyOssLogTrace)
	if !ok {
		return nil
	}
	return trace
}

// FormatOssLogTime 将时间格式化为统一的 UTC RFC3339 毫秒字符串；零值返回空字符串。
func FormatOssLogTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(ossLogTimeFormat)
}

// TruncateOssErrorMessage 按 UTF-8 rune 边界截断错误摘要，防止超长上游错误体膨胀结构化字段。
func TruncateOssErrorMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	runes := []rune(msg)
	if len(runes) <= maxOssLogErrorRunes {
		return msg
	}
	return string(runes[:maxOssLogErrorRunes]) + "...(truncated)"
}

// ExtractUpstreamRequestID 按优先级从上游 HTTP 响应头提取常见的供应商追踪 Request ID。
func ExtractUpstreamRequestID(headers http.Header) string {
	if len(headers) == 0 {
		return ""
	}
	for _, key := range upstreamRequestIDHeaderOrder {
		if val := strings.TrimSpace(headers.Get(key)); val != "" {
			return val
		}
	}
	return ""
}

// RecordOssUpstreamOrigin 在发起上游 HTTP 请求前记录脱敏后的 scheme://host；
// 未启用 OSS 日志或非目标路由时直接空操作返回。
func RecordOssUpstreamOrigin(c *gin.Context, reqURL *url.URL) {
	if reqURL == nil {
		return
	}
	if trace := GetOssLogTrace(c); trace != nil {
		trace.RecordUpstreamOrigin(reqURL.Scheme + "://" + reqURL.Host)
	}
}

// RecordOssUpstreamResponse 在收到上游 HTTP 响应后记录协议版本、原始未映射状态码与供应商 Request ID；
// 未启用 OSS 日志或非目标路由时直接空操作返回。
func RecordOssUpstreamResponse(c *gin.Context, reqURL *url.URL, resp *http.Response) {
	if resp == nil {
		return
	}
	trace := GetOssLogTrace(c)
	if trace == nil {
		return
	}
	var origin string
	if reqURL != nil {
		origin = reqURL.Scheme + "://" + reqURL.Host
	}
	trace.RecordUpstreamHTTP(origin, resp.Proto, resp.StatusCode, ExtractUpstreamRequestID(resp.Header))
}

// HasActiveAttempt 判断是否存在尚未调用 FinishAttempt 闭合的当前尝试。
func (t *OssLogTrace) HasActiveAttempt() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.activeAttemptIdx >= 0 && t.activeAttemptIdx < len(t.attempts)
}

// BeginAttempt 开启并记录一次新的上游渠道尝试，返回本次尝试的 1-based 序号。
func (t *OssLogTrace) BeginAttempt(attempt OssLogAttempt, startedAt time.Time) int {
	if t == nil {
		return 0
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	} else {
		startedAt = startedAt.UTC()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.attempts) >= maxOssLogAttemptsCap {
		t.activeAttemptIdx = -1
		return len(t.attempts)
	}
	attempt.Attempt = len(t.attempts) + 1
	attempt.startedAtTime = startedAt
	attempt.StartedAt = FormatOssLogTime(startedAt)
	if !attempt.IsMultiKey {
		attempt.MultiKeyIndex = nil
	} else if attempt.MultiKeyIndex != nil {
		idx := *attempt.MultiKeyIndex
		attempt.MultiKeyIndex = &idx
	}
	t.attempts = append(t.attempts, attempt)
	t.activeAttemptIdx = len(t.attempts) - 1
	return attempt.Attempt
}

// RecordUpstreamOrigin 记录当前活跃尝试的目标上游 scheme://host，即使后续建连失败也能定位目标域名。
func (t *OssLogTrace) RecordUpstreamOrigin(origin string) {
	if t == nil || origin == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.activeAttemptIdx < 0 || t.activeAttemptIdx >= len(t.attempts) {
		return
	}
	t.attempts[t.activeAttemptIdx].UpstreamOrigin = origin
}

// RecordUpstreamHTTP 在收到上游 HTTP 响应时记录原始协议、未映射状态码与供应商 Request ID。
func (t *OssLogTrace) RecordUpstreamHTTP(origin, proto string, statusCode int, upstreamRequestID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.activeAttemptIdx < 0 || t.activeAttemptIdx >= len(t.attempts) {
		return
	}
	cur := &t.attempts[t.activeAttemptIdx]
	if origin != "" {
		cur.UpstreamOrigin = origin
	}
	if proto != "" {
		cur.UpstreamProtocol = proto
	}
	if statusCode > 0 {
		cur.UpstreamHTTPStatus = statusCode
	}
	if upstreamRequestID != "" {
		cur.UpstreamRequestID = upstreamRequestID
	}
}

// FinishAttempt 完成当前活跃尝试并补齐独立耗时、模型核查、错误归因与重试决策。
func (t *OssLogTrace) FinishAttempt(out OssLogAttemptOutcome) {
	if t == nil {
		return
	}
	finishedAt := out.FinishedAt
	if finishedAt.IsZero() {
		finishedAt = time.Now().UTC()
	} else {
		finishedAt = finishedAt.UTC()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.activeAttemptIdx < 0 || t.activeAttemptIdx >= len(t.attempts) {
		return
	}
	cur := &t.attempts[t.activeAttemptIdx]
	cur.finishedAtTime = finishedAt
	cur.FinishedAt = FormatOssLogTime(finishedAt)
	if !cur.startedAtTime.IsZero() {
		cur.DurationMs = max(finishedAt.Sub(cur.startedAtTime).Milliseconds(), int64(0))
	}
	if out.TtftMs != nil {
		v := max(*out.TtftMs, int64(0))
		cur.TtftMs = &v
	}
	if out.UpstreamModel != "" {
		cur.UpstreamModel = out.UpstreamModel
	}
	if out.ResponseModel != "" {
		cur.ResponseModel = out.ResponseModel
	}
	cur.ModelMismatch = out.ModelMismatch
	if out.FinalRequestFormat != "" {
		cur.FinalRequestFormat = out.FinalRequestFormat
	}
	cur.StatusCode = out.StatusCode
	cur.Outcome = out.Outcome
	cur.ErrorSource = out.ErrorSource
	cur.ErrorCode = out.ErrorCode
	cur.ErrorType = out.ErrorType
	cur.ErrorMessage = TruncateOssErrorMessage(out.ErrorMessage)
	cur.Decision = out.Decision
	cur.DecisionReason = out.DecisionReason
	cur.DecisionSource = out.DecisionSource
	cur.HealthAction = out.HealthAction
	t.activeAttemptIdx = -1
}

// SetUsage 写入结算期的用量与计费只读快照。
func (t *OssLogTrace) SetUsage(usage OssLogUsage) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usage = usage
	t.hasUsage = true
}

// SetSummary 写入请求离开转发层时的最终结果与上游状态快照。
func (t *OssLogTrace) SetSummary(summary OssLogSummary) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	summary.ErrorMessage = TruncateOssErrorMessage(summary.ErrorMessage)
	summary.ConversionChain = slices.Clone(summary.ConversionChain)
	if summary.StreamStatus != nil {
		copied := *summary.StreamStatus
		summary.StreamStatus = &copied
	}
	t.summary = summary
	if !summary.FirstResponseTime.IsZero() {
		t.firstResponseTime = summary.FirstResponseTime.UTC()
	}
	t.hasSummary = true
}

// Snapshot 返回当前观测数据的深拷贝快照，供序列化阶段无锁消费。
func (t *OssLogTrace) Snapshot() OssLogTraceSnapshot {
	if t == nil {
		return OssLogTraceSnapshot{Attempts: []OssLogAttempt{}}
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	snap := OssLogTraceSnapshot{
		StartedAt:         t.startedAt,
		FirstResponseTime: t.firstResponseTime,
		HasSummary:        t.hasSummary,
		HasUsage:          t.hasUsage,
		Summary:           t.summary,
		Usage:             t.usage,
		Attempts:          make([]OssLogAttempt, len(t.attempts)),
	}
	snap.Summary.ConversionChain = slices.Clone(t.summary.ConversionChain)
	if t.summary.StreamStatus != nil {
		copied := *t.summary.StreamStatus
		snap.Summary.StreamStatus = &copied
	}
	for i := range t.attempts {
		a := t.attempts[i]
		if a.MultiKeyIndex != nil {
			idx := *a.MultiKeyIndex
			a.MultiKeyIndex = &idx
		}
		if a.TtftMs != nil {
			v := *a.TtftMs
			a.TtftMs = &v
		}
		snap.Attempts[i] = a
	}
	if n := len(t.attempts); n > 0 {
		last := t.attempts[n-1]
		snap.LastAttemptStart = last.startedAtTime
		snap.LastAttemptEnd = last.finishedAtTime
		if last.TtftMs != nil {
			v := *last.TtftMs
			snap.LastAttemptTTFTMs = &v
		}
	}
	return snap
}
