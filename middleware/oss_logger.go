package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

var logS3RegionRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// maxOssLogBodyBytes 限制单侧（请求体或响应体）缓存在内存中的最大日志字节数（32 MiB），
// 防止超大请求或大体积流式响应导致网关进程 OOM；超出部分照常透传但不再写入日志缓冲。
var maxOssLogBodyBytes = 32 << 20

type ossPutObjectFunc func(ctx context.Context, bucket, key string, data []byte) (requestID string, err error)

// currentOssUploader 保存启动期初始化的异步上传函数；未启用时为 nil，热路径无锁读取。
var currentOssUploader atomic.Pointer[ossPutObjectFunc]

// loadLogS3Config 按标准 Amazon S3 协议解析日志上传桶与客户端选项。
// 优先使用统一的 S3_* 环境变量（S3_LOG_BUCKET / S3_REGION / S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY /
// S3_ENDPOINT / S3_USE_PATH_STYLE）；若未配置 S3_LOG_BUCKET 但仍配置了旧 OSS_BUCKET，
// 则使用 OSS_* 凭证按阿里云 OSS S3 兼容端点平滑兼容（绝不混用两套凭证），二者均未配置时返回 enabled=false。
func loadLogS3Config() (bucket string, opts s3.Options, enabled bool, err error) {
	if s3Bucket := strings.TrimSpace(os.Getenv("S3_LOG_BUCKET")); s3Bucket != "" {
		region, _ := strings.CutPrefix(strings.TrimSpace(os.Getenv("S3_REGION")), "oss-")
		if region != "" && !logS3RegionRe.MatchString(region) {
			return "", s3.Options{}, true, fmt.Errorf("invalid S3_REGION %q (expected region ID such as ap-northeast-2)", region)
		}
		built, buildErr := service.BuildS3Options(service.S3ClientConfig{
			Region:          region,
			AccessKeyID:     os.Getenv("S3_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("S3_SECRET_ACCESS_KEY"),
			Endpoint:        os.Getenv("S3_ENDPOINT"),
			UsePathStyle:    strings.EqualFold(strings.TrimSpace(os.Getenv("S3_USE_PATH_STYLE")), "true"),
		})
		if buildErr != nil {
			return "", s3.Options{}, true, errors.New("S3_LOG_BUCKET is set, but S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY, or S3_REGION is missing")
		}
		return s3Bucket, built, true, nil
	}

	ossBucket := strings.TrimSpace(os.Getenv("OSS_BUCKET"))
	if ossBucket == "" {
		return "", s3.Options{}, false, nil
	}

	region, _ := strings.CutPrefix(strings.TrimSpace(os.Getenv("OSS_REGION")), "oss-")
	ak := strings.TrimSpace(os.Getenv("OSS_ACCESS_KEY_ID"))
	sk := strings.TrimSpace(os.Getenv("OSS_ACCESS_KEY_SECRET"))
	if ak == "" || sk == "" || region == "" {
		return "", s3.Options{}, true, errors.New("OSS_BUCKET is set, but OSS_ACCESS_KEY_ID, OSS_ACCESS_KEY_SECRET, or OSS_REGION is missing")
	}
	if !logS3RegionRe.MatchString(region) {
		return "", s3.Options{}, true, fmt.Errorf("invalid OSS_REGION %q (expected region ID such as ap-northeast-2)", region)
	}

	endpoint := strings.TrimSpace(os.Getenv("OSS_ENDPOINT"))
	if endpoint == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("OSS_INTERNAL")), "true") {
			endpoint = fmt.Sprintf("https://oss-%s-internal.aliyuncs.com", region)
		} else {
			endpoint = fmt.Sprintf("https://oss-%s.aliyuncs.com", region)
		}
	}

	built, buildErr := service.BuildS3Options(service.S3ClientConfig{
		Region:          region,
		AccessKeyID:     ak,
		SecretAccessKey: sk,
		Endpoint:        endpoint,
		UsePathStyle:    false,
	})
	if buildErr != nil {
		return "", s3.Options{}, true, buildErr
	}
	return ossBucket, built, true, nil
}

// OssInit 按环境变量按需初始化标准 Amazon S3 协议对象日志上传客户端。
// 优先读取 S3_LOG_BUCKET + S3_* 环境变量；未配置时兼容旧 OSS_BUCKET + OSS_* 并通过标准 S3 协议访问。
func OssInit() {
	bucket, opts, enabled, err := loadLogS3Config()
	if !enabled {
		return
	}
	if err != nil {
		common.FatalLog(common.LogText("%s", err.Error()))
		return
	}

	client := s3.New(opts)
	common.ConfigureOssLogBucket(bucket)
	fn := ossPutObjectFunc(func(ctx context.Context, targetBucket, key string, data []byte) (string, error) {
		// 显式传入 ContentLength 与可 Seek 的 bytes.Reader，确保 aws-sdk-go-v2 以标准单次 PUT 上传，
		// 兼容原生 AWS S3 与阿里云 OSS 等 S3 兼容存储。
		result, putErr := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:        aws.String(targetBucket),
			Key:           aws.String(key),
			Body:          bytes.NewReader(data),
			ContentLength: aws.Int64(int64(len(data))),
			ContentType:   aws.String("application/json"),
		})
		if putErr != nil {
			return "", putErr
		}
		if result != nil {
			return aws.ToString(result.ETag), nil
		}
		return "", nil
	})
	currentOssUploader.Store(&fn)
	common.SysLog(common.LogText("s3 object logger enabled"))
}

// shouldCaptureOssLog 判断当前 HTTP 请求是否属于需要记录到 OSS 的目标 LLM 推理路由。
// 仅匹配 POST 方法，排除模型列表查询（GET）、WebSocket 升级请求、Embedding 向量接口及异步视频任务路由。
func shouldCaptureOssLog(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	switch path {
	case "/v1/chat/completions",
		"/pg/chat/completions",
		"/v1/completions",
		"/v1/responses",
		"/v1/responses/compact",
		"/v1/messages":
		return true
	}
	if strings.HasPrefix(path, "/v1beta/models/") || strings.HasPrefix(path, "/v1/models/") {
		if strings.Contains(path, "embed") ||
			strings.HasSuffix(path, ":embedContent") ||
			strings.HasSuffix(path, ":batchEmbedContents") ||
			strings.HasSuffix(path, ":asyncBatchEmbedContent") ||
			strings.HasSuffix(path, ":countTokens") ||
			strings.HasSuffix(path, ":predictLongRunning") {
			return false
		}
		return true
	}
	return false
}

// ossRequestBodyReader 包装 c.Request.Body 实现延迟有界捕获：
// 仅当下游认证等中间件通过并真正消费请求体时，才边透传边记录前 maxOssLogBodyBytes 字节，
// 避免未认证请求（如 401）携带超大包体直接触发内存读取导致 DoS。
type ossRequestBodyReader struct {
	inner      io.ReadCloser
	mu         sync.Mutex
	buf        bytes.Buffer
	maxBytes   int
	totalBytes int64
	truncated  bool
}

func (r *ossRequestBodyReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.mu.Lock()
		r.totalBytes += int64(n)
		if r.buf.Len() < r.maxBytes {
			remain := min(n, r.maxBytes-r.buf.Len())
			r.buf.Write(p[:remain])
			if remain < n {
				r.truncated = true
			}
		} else {
			r.truncated = true
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *ossRequestBodyReader) Close() error {
	return r.inner.Close()
}

func (r *ossRequestBodyReader) snapshot() (string, int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String(), r.totalBytes, r.truncated
}

// ossResponseBodyWriter 包装 gin.ResponseWriter，统计写出次数、真实总字节数并有界缓存实际写出的响应字节。
type ossResponseBodyWriter struct {
	gin.ResponseWriter
	mu         sync.Mutex
	body       bytes.Buffer
	writeCount int
	maxBytes   int
	totalBytes int64
	truncated  bool
}

func (w *ossResponseBodyWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.mu.Lock()
	w.writeCount++
	if n > 0 {
		w.totalBytes += int64(n)
		if w.body.Len() < w.maxBytes {
			remain := min(n, w.maxBytes-w.body.Len())
			w.body.Write(b[:remain])
			if remain < n {
				w.truncated = true
			}
		} else {
			w.truncated = true
		}
	}
	w.mu.Unlock()
	return n, err
}

func (w *ossResponseBodyWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	w.mu.Lock()
	w.writeCount++
	if n > 0 {
		w.totalBytes += int64(n)
		if w.body.Len() < w.maxBytes {
			remain := min(n, w.maxBytes-w.body.Len())
			w.body.WriteString(s[:remain])
			if remain < n {
				w.truncated = true
			}
		} else {
			w.truncated = true
		}
	}
	w.mu.Unlock()
	return n, err
}

// Unwrap 允许 http.ResponseController 穿透访问底层 ResponseWriter（如设置写超时或 Flush）。
func (w *ossResponseBodyWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *ossResponseBodyWriter) snapshot() ([]byte, int, int64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.body.Bytes()), w.writeCount, w.totalBytes, w.truncated
}

// OssLogger 为命中的目标 LLM POST 请求挂载有界请求/响应捕获，
// 并在请求实际触发消费日志或错误日志（ContextKeyOssLogKey 非空）后，
// 同步提取上下文并序列化负载，随后通过 gopool.Go 异步上传至阿里云 OSS（不保证进程退出前排空，单次上传超时 2 分钟）。
func OssLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		uploaderPtr := currentOssUploader.Load()
		if uploaderPtr == nil || !shouldCaptureOssLog(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}

		reqStartedAt := time.Now().UTC()
		common.SetContextKey(c, constant.ContextKeyOssLogEligible, true)
		ossTrace := common.InitOssLogTrace(c, reqStartedAt)

		var reqCapture *ossRequestBodyReader
		if c.Request.Body != nil {
			reqCapture = &ossRequestBodyReader{
				inner:    c.Request.Body,
				maxBytes: maxOssLogBodyBytes,
			}
			c.Request.Body = reqCapture
		}

		bodyWriter := &ossResponseBodyWriter{
			ResponseWriter: c.Writer,
			maxBytes:       maxOssLogBodyBytes,
		}
		c.Writer = bodyWriter

		c.Next()

		ossKey := common.GetContextKeyString(c, constant.ContextKeyOssLogKey)
		if ossKey == "" {
			// 未产生消费日志或错误日志的请求（如 401/429/404）不上传 OSS。
			return
		}

		bucket := common.GetOssLogBucket()
		uploaderPtr = currentOssUploader.Load()
		if bucket == "" || uploaderPtr == nil {
			return
		}
		putFn := *uploaderPtr

		finishedAt := time.Now().UTC()

		var requestBody string
		var requestBytes int64
		var requestTruncated bool
		if reqCapture != nil {
			requestBody, requestBytes, requestTruncated = reqCapture.snapshot()
		}
		if requestBytes == 0 {
			if storageVal, exists := c.Get(common.KeyBodyStorage); exists && storageVal != nil {
				// 兼容测试或上游中间件直接预置 common.KeyBodyStorage 而未读取 c.Request.Body 的场景。
				if bs, ok := storageVal.(common.BodyStorage); ok {
					if _, err := bs.Seek(0, io.SeekStart); err == nil {
						if rawBytes, readErr := io.ReadAll(io.LimitReader(bs, int64(maxOssLogBodyBytes)+1)); readErr == nil {
							if len(rawBytes) > maxOssLogBodyBytes {
								requestBody = string(rawBytes[:maxOssLogBodyBytes])
								requestTruncated = true
								if size, seekErr := bs.Seek(0, io.SeekEnd); seekErr == nil {
									requestBytes = size
								} else {
									requestBytes = int64(len(rawBytes))
								}
							} else {
								requestBody = string(rawBytes)
								requestBytes = int64(len(rawBytes))
							}
						}
						_, _ = bs.Seek(0, io.SeekStart)
					}
				}
			}
		}

		respBytes, writeCount, responseBytes, responseTruncated := bodyWriter.snapshot()
		respContentType := c.Writer.Header().Get("Content-Type")
		mediaType, _, _ := strings.Cut(strings.ToLower(respContentType), ";")
		var isStreamingMedia bool
		switch strings.TrimSpace(mediaType) {
		case "text/event-stream",
			"application/octet-stream",
			"application/x-ndjson",
			"application/stream+json":
			isStreamingMedia = true
		}
		isStreaming := writeCount > 1 || isStreamingMedia

		var responseValue any = string(respBytes)
		if !isStreaming {
			trimmed := bytes.TrimSpace(respBytes)
			if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
				// 使用 RawMessage 直接内嵌已校验完整的原始 JSON，避免经 map[string]any 重编解码丢失 64 位整数精度。
				var raw common.RawMessage
				if err := common.DecodeJsonBody(bytes.NewReader(trimmed), &raw); err == nil {
					responseValue = raw
				}
			}
		}

		var modelMapping any = ""
		if rawMapping, ok := common.GetContextKey(c, constant.ContextKeyChannelModelMapping); ok && rawMapping != nil {
			switch v := rawMapping.(type) {
			case map[string]string:
				if len(v) > 0 {
					modelMapping = v
				}
			case map[string]any:
				if len(v) > 0 {
					modelMapping = v
				}
			case string:
				if v != "" {
					modelMapping = v
				}
			default:
				modelMapping = v
			}
		}

		traceSnap := ossTrace.Snapshot()
		attempts := traceSnap.Attempts
		if attempts == nil {
			attempts = []common.OssLogAttempt{}
		}

		usage := traceSnap.Usage
		if !traceSnap.HasUsage {
			usage = extractOssLogUsageFromContext(c)
		}

		startedAt := traceSnap.StartedAt
		if startedAt.IsZero() {
			startedAt = reqStartedAt
		}
		totalDurationMs := max(finishedAt.Sub(startedAt).Milliseconds(), int64(0))
		var upstreamDurationMs int64
		if n := len(attempts); n > 0 {
			upstreamDurationMs = attempts[n-1].DurationMs
			if upstreamDurationMs == 0 && !traceSnap.LastAttemptStart.IsZero() && traceSnap.LastAttemptEnd.IsZero() {
				upstreamDurationMs = max(finishedAt.Sub(traceSnap.LastAttemptStart).Milliseconds(), int64(0))
			}
		}
		var ttftMs *int64
		if !traceSnap.FirstResponseTime.IsZero() && !traceSnap.FirstResponseTime.Before(startedAt) {
			ms := traceSnap.FirstResponseTime.Sub(startedAt).Milliseconds()
			ttftMs = &ms
		}
		attemptTtftMs := traceSnap.LastAttemptTTFTMs
		if attemptTtftMs == nil && len(attempts) == 0 && ttftMs != nil {
			ms := *ttftMs
			attemptTtftMs = &ms
		}
		var generationMs *int64
		if !traceSnap.FirstResponseTime.IsZero() {
			endBase := traceSnap.LastAttemptEnd
			if endBase.IsZero() {
				endBase = finishedAt
			}
			if !endBase.Before(traceSnap.FirstResponseTime) {
				ms := endBase.Sub(traceSnap.FirstResponseTime).Milliseconds()
				generationMs = &ms
			}
		} else if !isStreaming && upstreamDurationMs > 0 {
			ms := upstreamDurationMs
			generationMs = &ms
		}
		var outputTps *float64
		if usage.CompletionTokens > 0 {
			var genMs int64
			switch {
			case generationMs != nil && *generationMs > 0:
				genMs = *generationMs
			case !isStreaming && upstreamDurationMs > 0:
				genMs = upstreamDurationMs
			case totalDurationMs > 0:
				genMs = totalDurationMs
			}
			if genMs > 0 {
				tps := math.Round(float64(usage.CompletionTokens)/(float64(genMs)/1000.0)*100) / 100
				outputTps = &tps
			}
		}
		timing := common.OssLogTiming{
			StartedAt:          common.FormatOssLogTime(startedAt),
			FinishedAt:         common.FormatOssLogTime(finishedAt),
			TotalDurationMs:    totalDurationMs,
			UpstreamDurationMs: upstreamDurationMs,
			TtftMs:             ttftMs,
			AttemptTtftMs:      attemptTtftMs,
			GenerationMs:       generationMs,
			OutputTps:          outputTps,
		}

		httpStatus := c.Writer.Status()
		outcome := traceSnap.Summary.Outcome
		if outcome == "" {
			switch {
			case httpStatus >= http.StatusOK && httpStatus < http.StatusMultipleChoices:
				outcome = "success"
			case httpStatus >= http.StatusBadRequest && httpStatus < http.StatusInternalServerError &&
				httpStatus != http.StatusUnauthorized && httpStatus != http.StatusForbidden &&
				httpStatus != http.StatusRequestTimeout && httpStatus != http.StatusTooManyRequests:
				outcome = "ignored"
			default:
				outcome = "failure"
			}
		}
		result := common.OssLogResult{
			Outcome:           outcome,
			HTTPStatus:        httpStatus,
			AttemptCount:      len(attempts),
			RetryCount:        max(len(attempts)-1, 0),
			ErrorSource:       traceSnap.Summary.ErrorSource,
			ErrorCode:         traceSnap.Summary.ErrorCode,
			ErrorType:         traceSnap.Summary.ErrorType,
			ErrorMessage:      traceSnap.Summary.ErrorMessage,
			AdminRejectReason: common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason),
			StreamStatus:      traceSnap.Summary.StreamStatus,
		}

		channelID := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
		channelType := common.GetContextKeyInt(c, constant.ContextKeyChannelType)
		isMultiKey := common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey)
		var multiKeyIndex *int
		if isMultiKey {
			idx := common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
			multiKeyIndex = &idx
		}
		conversionChain := traceSnap.Summary.ConversionChain
		if conversionChain == nil {
			conversionChain = []string{}
		}
		upstream := common.OssLogUpstream{
			ChannelID:          channelID,
			ChannelName:        common.GetContextKeyString(c, constant.ContextKeyChannelName),
			ChannelType:        channelType,
			ChannelTypeName:    constant.GetChannelTypeName(channelType),
			UpstreamOrigin:     common.GetContextKeyString(c, constant.ContextKeyUpstreamRequestOrigin),
			UpstreamRequestID:  c.GetString(common.UpstreamRequestIdKey),
			IsMultiKey:         isMultiKey,
			MultiKeyIndex:      multiKeyIndex,
			RelayFormat:        traceSnap.Summary.RelayFormat,
			FinalRequestFormat: traceSnap.Summary.FinalRequestFormat,
			ConversionChain:    conversionChain,
			IsModelMapped:      traceSnap.Summary.IsModelMapped,
			UpstreamModel:      traceSnap.Summary.UpstreamModel,
			ResponseModel:      traceSnap.Summary.ResponseModel,
			ModelMismatch:      traceSnap.Summary.ModelMismatch,
			ReasoningEffort:    traceSnap.Summary.ReasoningEffort,
		}
		if len(attempts) == 0 && channelID > 0 && common.MemoryCacheEnabled {
			if ch, err := model.CacheGetChannel(channelID); err == nil && ch != nil {
				upstream.ChannelTag = ch.GetTag()
				upstream.ChannelGroup = ch.Group
				upstream.ChannelPriority = ch.GetPriority()
				upstream.ChannelWeight = ch.GetWeight()
			}
		}
		if n := len(attempts); n > 0 {
			last := attempts[n-1]
			upstream.ChannelID = last.ChannelID
			upstream.ChannelName = last.ChannelName
			upstream.ChannelTag = last.ChannelTag
			upstream.ChannelType = last.ChannelType
			upstream.ChannelTypeName = last.ChannelTypeName
			upstream.ChannelGroup = last.ChannelGroup
			upstream.ChannelPriority = last.ChannelPriority
			upstream.ChannelWeight = last.ChannelWeight
			upstream.IsMultiKey = last.IsMultiKey
			upstream.MultiKeyIndex = last.MultiKeyIndex
			if last.UpstreamOrigin != "" {
				upstream.UpstreamOrigin = last.UpstreamOrigin
			}
			upstream.UpstreamProtocol = last.UpstreamProtocol
			upstream.UpstreamHTTPStatus = last.UpstreamHTTPStatus
			if last.UpstreamRequestID != "" {
				upstream.UpstreamRequestID = last.UpstreamRequestID
			}
			if upstream.FinalRequestFormat == "" {
				upstream.FinalRequestFormat = last.FinalRequestFormat
			}
			if upstream.UpstreamModel == "" {
				upstream.UpstreamModel = last.UpstreamModel
			}
			if upstream.ResponseModel == "" {
				upstream.ResponseModel = last.ResponseModel
				upstream.ModelMismatch = last.ModelMismatch
			}
		}

		bodyMeta := common.OssLogBodyMeta{
			RequestBytes:        requestBytes,
			ResponseBytes:       responseBytes,
			RequestTruncated:    requestTruncated,
			ResponseTruncated:   responseTruncated,
			ResponseWriteCount:  writeCount,
			ResponseContentType: respContentType,
		}

		// 必须在当前请求 goroutine 内同步读取 *gin.Context 并完成 JSON 序列化，
		// 严禁在异步上传 goroutine 中访问 Gin 上下文（Gin 会在请求返回后复用 Context）。
		payload := map[string]any{
			"schema_version": common.OssLogSchemaVersion,
			"username":       common.GetContextKeyString(c, constant.ContextKeyUserName),
			"user_id":        common.GetContextKeyInt(c, constant.ContextKeyUserId),
			"token_id":       common.GetContextKeyInt(c, constant.ContextKeyTokenId),
			"token_name":     c.GetString("token_name"),
			"group":          common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
			"user_group":     common.GetContextKeyString(c, constant.ContextKeyUserGroup),
			"channel_id":     upstream.ChannelID,
			"channel_name":   upstream.ChannelName,
			"original_model": common.GetContextKeyString(c, constant.ContextKeyOriginalModel),
			"model_mapping":  modelMapping,
			"request_id":     c.GetString(common.RequestIdKey),
			"request_path":   c.Request.URL.Path,
			"is_streaming":   isStreaming,
			"request":        requestBody,
			"response":       responseValue,
			"errors":         c.Errors.Errors(),
			"timing":         timing,
			"result":         result,
			"upstream":       upstream,
			"usage":          usage,
			"attempts":       attempts,
			"body_meta":      bodyMeta,
		}

		data, err := common.Marshal(payload)
		if err != nil {
			common.SysError(common.LogText("failed to marshal OSS log object %s: %v", ossKey, err))
			return
		}

		gopool.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			reqID, uploadErr := putFn(ctx, bucket, ossKey, data)
			if uploadErr != nil {
				common.SysError(common.LogText("failed to upload OSS log object %s: %v", ossKey, uploadErr))
				return
			}
			if common.DebugEnabled {
				common.SysLog(common.LogText("uploaded OSS log object %s (request_id=%s)", ossKey, reqID))
			}
		})
	}
}

// extractOssLogUsageFromContext 直接从主仓原生写入的 ContextKeyConsumeLog 及其 LogOther 只读快照中
// 提取用量、缓存细分与计费倍率，避免侵入 service 层的计费结算源码。
func extractOssLogUsageFromContext(c *gin.Context) common.OssLogUsage {
	usage := common.OssLogUsage{
		LocalCountTokens: common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens),
	}
	consumeParams, ok := common.GetContextKeyType[*model.RecordConsumeLogParams](c, constant.ContextKeyConsumeLog)
	if !ok || consumeParams == nil {
		return usage
	}
	usage.PromptTokens = consumeParams.PromptTokens
	usage.CompletionTokens = consumeParams.CompletionTokens
	usage.TotalTokens = consumeParams.PromptTokens + consumeParams.CompletionTokens
	usage.Quota = consumeParams.Quota
	usage.BillingModel = consumeParams.ModelName
	for _, msg := range consumeParams.Content {
		if msg != nil && (msg.Key == "Upstream returned no usage" || msg.Key == "Possibly an upstream timeout") {
			usage.UpstreamUsageMissing = true
			break
		}
	}

	other := consumeParams.Other.Snapshot()
	if len(other) == 0 {
		return usage
	}
	usage.CacheReadTokens = ossMapInt(other, "cache_tokens")
	usage.CacheCreationTokens = ossMapInt(other, "cache_write_tokens")
	if usage.CacheCreationTokens == 0 {
		usage.CacheCreationTokens = ossMapInt(other, "cache_creation_tokens")
	}
	usage.CacheCreationTokens5m = ossMapInt(other, "cache_creation_tokens_5m")
	usage.CacheCreationTokens1h = ossMapInt(other, "cache_creation_tokens_1h")
	usage.CacheCreationTokens12h = ossMapInt(other, "cache_creation_tokens_12h")
	usage.ImageTokens = ossMapInt(other, "image_output")
	usage.AudioTokens = ossMapInt(other, "audio_input_token_count")
	if usage.AudioTokens == 0 {
		usage.AudioTokens = ossMapInt(other, "audio_input") + ossMapInt(other, "audio_output")
	}
	if emptyFailure, ok := other["empty_failure"].(bool); ok {
		usage.EmptyFailure = emptyFailure
	}
	usage.UsageSemantic = ossMapString(other, "usage_semantic")
	if usage.UsageSemantic == "" {
		usage.UsageSemantic = "openai"
	}
	usage.BillingSource = ossMapString(other, "billing_source")
	if usage.BillingSource == "" {
		usage.BillingSource = "wallet"
	}
	usage.ModelRatio = ossMapFloat(other, "model_ratio")
	usage.CompletionRatio = ossMapFloat(other, "completion_ratio")
	usage.GroupRatio = ossMapFloat(other, "group_ratio")
	usage.ModelPrice = ossMapFloat(other, "model_price")
	if adminInfo, ok := other["admin_info"].(map[string]any); ok {
		usage.UsageBillingPath = ossMapString(adminInfo, "usage_billing_path")
		if bm := ossMapString(adminInfo, "billing_model"); bm != "" {
			usage.BillingModel = bm
		}
	}
	return usage
}

func ossMapInt(m map[string]any, key string) int {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func ossMapFloat(m map[string]any, key string) float64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

func ossMapString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}
