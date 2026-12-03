package middleware

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// maxOssLogBodyBytes 限制单侧（请求体或响应体）缓存在内存中的最大日志字节数（32 MiB），
// 防止超大请求或大体积流式响应导致网关进程 OOM；超出部分照常透传但不再写入日志缓冲。
const maxOssLogBodyBytes = 32 << 20

type ossPutObjectFunc func(ctx context.Context, bucket, key string, data []byte) (requestID string, err error)

// currentOssUploader 保存启动期初始化的异步上传函数；未启用时为 nil，热路径无锁读取。
var currentOssUploader atomic.Pointer[ossPutObjectFunc]

// OssInit 按环境变量按需初始化阿里云 OSS 客户端。
// 未配置 OSS_BUCKET 时视为不启用并直接返回；配置 OSS_BUCKET 后要求同时提供合法的
// OSS_ACCESS_KEY_ID、OSS_ACCESS_KEY_SECRET 与 OSS_REGION，并通过 OSS_INTERNAL=true 切换内网/公网访问。
func OssInit() {
	bucket := strings.TrimSpace(os.Getenv("OSS_BUCKET"))
	if bucket == "" {
		return
	}

	accessKeyID := strings.TrimSpace(os.Getenv("OSS_ACCESS_KEY_ID"))
	accessKeySecret := strings.TrimSpace(os.Getenv("OSS_ACCESS_KEY_SECRET"))
	region, _ := strings.CutPrefix(strings.TrimSpace(os.Getenv("OSS_REGION")), "oss-")
	useInternal := os.Getenv("OSS_INTERNAL") == "true"

	if accessKeyID == "" || accessKeySecret == "" || region == "" {
		common.FatalLog(common.LogText("OSS_BUCKET is set, but OSS_ACCESS_KEY_ID, OSS_ACCESS_KEY_SECRET, or OSS_REGION is missing"))
		return
	}
	if !oss.IsValidRegion(region) {
		common.FatalLog(common.LogText("invalid OSS_REGION %q (expected region ID such as cn-hangzhou)", region))
		return
	}

	cfg := buildOssClientConfig(accessKeyID, accessKeySecret, region, useInternal)
	client := oss.NewClient(cfg)
	common.ConfigureOssLogBucket(bucket)
	fn := ossPutObjectFunc(func(ctx context.Context, targetBucket, key string, data []byte) (string, error) {
		result, err := client.PutObject(ctx, &oss.PutObjectRequest{
			Bucket:      oss.Ptr(targetBucket),
			Key:         oss.Ptr(key),
			Body:        bytes.NewReader(data),
			ContentType: oss.Ptr("application/json"),
		})
		if err != nil {
			return "", err
		}
		var reqID string
		if result != nil && result.Headers != nil {
			reqID = result.Headers.Get("X-Oss-Request-Id")
		}
		return reqID, nil
	})
	currentOssUploader.Store(&fn)
	common.SysLog(common.LogText("aliyun oss logger enabled"))
}

func buildOssClientConfig(accessKeyID, accessKeySecret, region string, useInternal bool) *oss.Config {
	cfg := oss.LoadDefaultConfig().
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKeyID, accessKeySecret)).
		WithRegion(region).
		WithConnectTimeout(10 * time.Second).
		WithReadWriteTimeout(60 * time.Second)
	if useInternal {
		cfg = cfg.WithUseInternalEndpoint(true)
	}
	return cfg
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
	inner    io.ReadCloser
	mu       sync.Mutex
	buf      bytes.Buffer
	maxBytes int
}

func (r *ossRequestBodyReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.mu.Lock()
		if r.buf.Len() < r.maxBytes {
			remain := min(n, r.maxBytes-r.buf.Len())
			r.buf.Write(p[:remain])
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *ossRequestBodyReader) Close() error {
	return r.inner.Close()
}

func (r *ossRequestBodyReader) capturedString() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func (r *ossRequestBodyReader) capturedLen() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Len()
}

// ossResponseBodyWriter 包装 gin.ResponseWriter，统计写出次数并有界缓存实际写出的响应字节。
type ossResponseBodyWriter struct {
	gin.ResponseWriter
	mu         sync.Mutex
	body       bytes.Buffer
	writeCount int
	maxBytes   int
}

func (w *ossResponseBodyWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.mu.Lock()
	w.writeCount++
	if n > 0 && w.body.Len() < w.maxBytes {
		remain := min(n, w.maxBytes-w.body.Len())
		w.body.Write(b[:remain])
	}
	w.mu.Unlock()
	return n, err
}

func (w *ossResponseBodyWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	w.mu.Lock()
	w.writeCount++
	if n > 0 && w.body.Len() < w.maxBytes {
		remain := min(n, w.maxBytes-w.body.Len())
		w.body.WriteString(s[:remain])
	}
	w.mu.Unlock()
	return n, err
}

// Unwrap 允许 http.ResponseController 穿透访问底层 ResponseWriter（如设置写超时或 Flush）。
func (w *ossResponseBodyWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *ossResponseBodyWriter) snapshot() ([]byte, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.body.Bytes()), w.writeCount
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

		common.SetContextKey(c, constant.ContextKeyOssLogEligible, true)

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

		var requestBody string
		if reqCapture != nil && reqCapture.capturedLen() > 0 {
			requestBody = reqCapture.capturedString()
		} else if storageVal, exists := c.Get(common.KeyBodyStorage); exists && storageVal != nil {
			// 兼容测试或上游中间件直接预置 common.KeyBodyStorage 而未读取 c.Request.Body 的场景。
			if bs, ok := storageVal.(common.BodyStorage); ok {
				if _, err := bs.Seek(0, io.SeekStart); err == nil {
					if rawBytes, readErr := io.ReadAll(io.LimitReader(bs, maxOssLogBodyBytes)); readErr == nil {
						requestBody = string(rawBytes)
					}
					_, _ = bs.Seek(0, io.SeekStart)
				}
			}
		}

		respBytes, writeCount := bodyWriter.snapshot()
		mediaType, _, _ := strings.Cut(strings.ToLower(c.Writer.Header().Get("Content-Type")), ";")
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

		// 必须在当前请求 goroutine 内同步读取 *gin.Context 并完成 JSON 序列化，
		// 严禁在异步上传 goroutine 中访问 Gin 上下文（Gin 会在请求返回后复用 Context）。
		payload := map[string]any{
			"username":       common.GetContextKeyString(c, constant.ContextKeyUserName),
			"user_id":        common.GetContextKeyInt(c, constant.ContextKeyUserId),
			"token_id":       common.GetContextKeyInt(c, constant.ContextKeyTokenId),
			"token_name":     c.GetString("token_name"),
			"group":          common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
			"user_group":     common.GetContextKeyString(c, constant.ContextKeyUserGroup),
			"channel_id":     common.GetContextKeyInt(c, constant.ContextKeyChannelId),
			"channel_name":   common.GetContextKeyString(c, constant.ContextKeyChannelName),
			"original_model": common.GetContextKeyString(c, constant.ContextKeyOriginalModel),
			"model_mapping":  modelMapping,
			"request_id":     c.GetString(common.RequestIdKey),
			"request_path":   c.Request.URL.Path,
			"is_streaming":   isStreaming,
			"request":        requestBody,
			"response":       responseValue,
			"errors":         c.Errors.Errors(),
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
