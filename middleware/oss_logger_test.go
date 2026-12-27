package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type capturedOssUpload struct {
	bucket string
	key    string
	data   []byte
}

func setupMockOssUploader(t *testing.T, bucket string) <-chan capturedOssUpload {
	t.Helper()
	prevBucket := common.GetOssLogBucket()
	prevUploader := currentOssUploader.Load()
	uploads := make(chan capturedOssUpload, 8)

	common.ConfigureOssLogBucket(bucket)
	mockFn := ossPutObjectFunc(func(ctx context.Context, targetBucket, key string, data []byte) (string, error) {
		uploads <- capturedOssUpload{
			bucket: targetBucket,
			key:    key,
			data:   bytes.Clone(data),
		}
		return "oss-req-123", nil
	})
	currentOssUploader.Store(&mockFn)

	t.Cleanup(func() {
		currentOssUploader.Store(prevUploader)
		common.ConfigureOssLogBucket(prevBucket)
	})
	return uploads
}

type trackingReadCloser struct {
	inner     io.Reader
	readBytes atomic.Int64
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	r.readBytes.Add(int64(n))
	return n, err
}

func (r *trackingReadCloser) Close() error {
	return nil
}

func TestShouldCaptureOssLog(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{name: "chat completions", method: http.MethodPost, path: "/v1/chat/completions", want: true},
		{name: "playground chat completions", method: http.MethodPost, path: "/pg/chat/completions", want: true},
		{name: "legacy completions", method: http.MethodPost, path: "/v1/completions", want: true},
		{name: "responses", method: http.MethodPost, path: "/v1/responses", want: true},
		{name: "responses compact", method: http.MethodPost, path: "/v1/responses/compact", want: true},
		{name: "claude messages", method: http.MethodPost, path: "/v1/messages", want: true},
		{name: "gemini v1beta generateContent", method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent", want: true},
		{name: "v1 models generateContent", method: http.MethodPost, path: "/v1/models/gemini-2.5-flash:generateContent", want: true},
		{name: "get models list excluded", method: http.MethodGet, path: "/v1/models", want: false},
		{name: "get responses websocket excluded", method: http.MethodGet, path: "/v1/responses", want: false},
		{name: "get realtime websocket excluded", method: http.MethodGet, path: "/v1/realtime", want: false},
		{name: "post embeddings excluded", method: http.MethodPost, path: "/v1/embeddings", want: false},
		{name: "gemini countTokens excluded", method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:countTokens", want: false},
		{name: "v1 gemini countTokens excluded", method: http.MethodPost, path: "/v1/models/gemini-2.5-flash:countTokens", want: false},
		{name: "veo predictLongRunning excluded", method: http.MethodPost, path: "/v1beta/models/veo-2.0:predictLongRunning", want: false},
		{name: "v1beta gemini embedContent excluded", method: http.MethodPost, path: "/v1beta/models/vec-alias:embedContent", want: false},
		{name: "v1beta gemini batchEmbedContents excluded", method: http.MethodPost, path: "/v1beta/models/vec-alias:batchEmbedContents", want: false},
		{name: "v1 gemini embedContent excluded", method: http.MethodPost, path: "/v1/models/vec-alias:embedContent", want: false},
		{name: "v1 gemini batchEmbedContents excluded", method: http.MethodPost, path: "/v1/models/vec-alias:batchEmbedContents", want: false},
		{name: "v1beta gemini asyncBatchEmbedContent excluded", method: http.MethodPost, path: "/v1beta/models/vec-alias:asyncBatchEmbedContent", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shouldCaptureOssLog(tc.method, tc.path))
		})
	}
}

func TestLoadLogS3ConfigAndOssInit(t *testing.T) {
	t.Run("unified S3_* config supports Aliyun OSS endpoint with virtual-hosted style", func(t *testing.T) {
		t.Setenv("S3_LOG_BUCKET", "mp-llm-proxy-logs")
		t.Setenv("S3_REGION", "ap-northeast-2")
		t.Setenv("S3_ACCESS_KEY_ID", "test-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "test-sk")
		t.Setenv("S3_ENDPOINT", "https://oss-ap-northeast-2-internal.aliyuncs.com")
		t.Setenv("S3_USE_PATH_STYLE", "false")
		t.Setenv("OSS_BUCKET", "")

		bucket, opts, enabled, err := loadLogS3Config()
		require.NoError(t, err)
		assert.True(t, enabled)
		assert.Equal(t, "mp-llm-proxy-logs", bucket)
		assert.Equal(t, "ap-northeast-2", opts.Region)
		require.NotNil(t, opts.BaseEndpoint)
		assert.Equal(t, "https://oss-ap-northeast-2-internal.aliyuncs.com", *opts.BaseEndpoint)
		assert.False(t, opts.UsePathStyle)
		assert.Equal(t, aws.RequestChecksumCalculationWhenRequired, opts.RequestChecksumCalculation)
		assert.Equal(t, aws.ResponseChecksumValidationWhenRequired, opts.ResponseChecksumValidation)
	})

	t.Run("unified S3_* config supports native AWS S3 without endpoint", func(t *testing.T) {
		t.Setenv("S3_LOG_BUCKET", "aws-llm-logs")
		t.Setenv("S3_REGION", "ap-southeast-2")
		t.Setenv("S3_ACCESS_KEY_ID", "aws-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "aws-sk")
		t.Setenv("S3_ENDPOINT", "")
		t.Setenv("S3_USE_PATH_STYLE", "")

		bucket, opts, enabled, err := loadLogS3Config()
		require.NoError(t, err)
		assert.True(t, enabled)
		assert.Equal(t, "aws-llm-logs", bucket)
		assert.Equal(t, "ap-southeast-2", opts.Region)
		assert.Nil(t, opts.BaseEndpoint)
		assert.False(t, opts.UsePathStyle)
	})

	t.Run("legacy OSS_* env derives S3-compatible OSS endpoints without mixing S3_*", func(t *testing.T) {
		t.Setenv("S3_LOG_BUCKET", "")
		t.Setenv("OSS_BUCKET", "mp-llm-proxy-logs")
		t.Setenv("OSS_REGION", "oss-ap-northeast-2")
		t.Setenv("OSS_ACCESS_KEY_ID", "oss-ak")
		t.Setenv("OSS_ACCESS_KEY_SECRET", "oss-sk")
		t.Setenv("OSS_ENDPOINT", "")
		t.Setenv("OSS_INTERNAL", "false")

		bucket, opts, enabled, err := loadLogS3Config()
		require.NoError(t, err)
		assert.True(t, enabled)
		assert.Equal(t, "mp-llm-proxy-logs", bucket)
		assert.Equal(t, "ap-northeast-2", opts.Region)
		require.NotNil(t, opts.BaseEndpoint)
		assert.Equal(t, "https://oss-ap-northeast-2.aliyuncs.com", *opts.BaseEndpoint)
		assert.False(t, opts.UsePathStyle)

		t.Setenv("OSS_INTERNAL", "true")
		_, internalOpts, _, err := loadLogS3Config()
		require.NoError(t, err)
		require.NotNil(t, internalOpts.BaseEndpoint)
		assert.Equal(t, "https://oss-ap-northeast-2-internal.aliyuncs.com", *internalOpts.BaseEndpoint)
	})

	t.Run("OssInit no-op when unset and enables with S3_LOG_BUCKET or OSS_BUCKET", func(t *testing.T) {
		prevBucket := common.GetOssLogBucket()
		prevUploader := currentOssUploader.Load()
		t.Cleanup(func() {
			currentOssUploader.Store(prevUploader)
			common.ConfigureOssLogBucket(prevBucket)
		})

		currentOssUploader.Store(nil)
		common.ConfigureOssLogBucket("")
		t.Setenv("S3_LOG_BUCKET", "")
		t.Setenv("OSS_BUCKET", "")
		OssInit()
		assert.Nil(t, currentOssUploader.Load())
		assert.Empty(t, common.GetOssLogBucket())

		t.Setenv("S3_LOG_BUCKET", "my-s3-log-bucket")
		t.Setenv("S3_REGION", "ap-northeast-2")
		t.Setenv("S3_ACCESS_KEY_ID", "test-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "test-sk")
		t.Setenv("S3_ENDPOINT", "https://oss-ap-northeast-2-internal.aliyuncs.com")
		OssInit()
		assert.NotNil(t, currentOssUploader.Load())
		assert.Equal(t, "my-s3-log-bucket", common.GetOssLogBucket())
	})
}

func TestOssLoggerSkipsUnreadAndUnloggedRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	uploads := setupMockOssUploader(t, "test-bucket")

	t.Run("401 unauthorized aborts without reading request body", func(t *testing.T) {
		router := gin.New()
		router.Use(OssLogger())
		router.POST("/v1/chat/completions", func(c *gin.Context) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		})

		tracker := &trackingReadCloser{inner: bytes.NewReader([]byte(`{"model":"gpt-4o"}`))}
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", tracker)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, int64(0), tracker.readBytes.Load(), "unauthenticated request body must not be read")
		select {
		case got := <-uploads:
			t.Fatalf("unexpected OSS upload for 401 request: %+v", got)
		default:
		}
	})

	t.Run("429 without consume or error log does not upload", func(t *testing.T) {
		router := gin.New()
		router.Use(OssLogger())
		router.POST("/v1/chat/completions", func(c *gin.Context) {
			_, _ = io.ReadAll(c.Request.Body)
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate_limited"})
		})

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"gpt-4o"}`)))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		select {
		case got := <-uploads:
			t.Fatalf("unexpected OSS upload without consume/error log: %+v", got)
		default:
		}
	})
}

func TestOssLoggerGzipAndStreamingCapture(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevLogConsume := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() {
		common.LogConsumeEnabled = prevLogConsume
	})

	uploads := setupMockOssUploader(t, "audit-bucket")

	t.Run("gzip request and non-streaming json response", func(t *testing.T) {
		router := gin.New()
		router.Use(DecompressRequestMiddleware())
		router.Use(BodyStorageCleanup())
		router.Use(OssLogger())
		router.POST("/v1/chat/completions", func(c *gin.Context) {
			c.Set(common.RequestIdKey, "20261202gzipreq01")
			c.Set("username", "alice")
			c.Set("token_name", "prod-key")
			common.SetContextKey(c, constant.ContextKeyUserId, 11)
			common.SetContextKey(c, constant.ContextKeyTokenId, 99)
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "vip")
			common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(c, constant.ContextKeyChannelId, 3)
			common.SetContextKey(c, constant.ContextKeyChannelName, "openai-primary")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-4o")
			common.SetContextKey(c, constant.ContextKeyChannelModelMapping, map[string]string{"gpt-4o": "gpt-4o-2024"})

			bs, err := common.GetBodyStorage(c)
			require.NoError(t, err)
			_, err = io.ReadAll(bs)
			require.NoError(t, err)

			model.RecordConsumeLog(c, 11, model.RecordConsumeLogParams{
				TokenName: "prod-key",
				TokenId:   99,
				ModelName: "gpt-4o",
				Quota:     500,
			})
			c.Data(http.StatusOK, "application/json", []byte(`{"id":"chatcmpl-1","fingerprint_id":9007199254740993,"choices":[{"index":0}]}`))
		})

		rawReq := `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, err := gz.Write([]byte(rawReq))
		require.NoError(t, err)
		require.NoError(t, gz.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &gzBuf)
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var uploaded capturedOssUpload
		select {
		case uploaded = <-uploads:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async OSS upload")
		}

		assert.Equal(t, "audit-bucket", uploaded.bucket)
		assert.Equal(t, "newapi_logs/20261202/11/99/20261202gzipreq01.json", uploaded.key)
		assert.Contains(t, string(uploaded.data), `"fingerprint_id":9007199254740993`, "64-bit integer precision must be preserved in non-streaming JSON response")

		var doc map[string]any
		require.NoError(t, common.Unmarshal(uploaded.data, &doc))
		assert.Equal(t, rawReq, doc["request"])
		assert.Equal(t, float64(99), doc["token_id"])
		assert.Equal(t, float64(3), doc["channel_id"])
		assert.Equal(t, "openai-primary", doc["channel_name"])
		assert.Equal(t, "gpt-4o", doc["original_model"])
		assert.Equal(t, map[string]any{"gpt-4o": "gpt-4o-2024"}, doc["model_mapping"])
		assert.Equal(t, false, doc["is_streaming"])
		respObj, ok := doc["response"].(map[string]any)
		require.True(t, ok, "non-streaming JSON response should be decoded as JSON object")
		assert.Equal(t, "chatcmpl-1", respObj["id"])
	})

	t.Run("streaming sse response with BodyStorage fallback and empty mapping", func(t *testing.T) {
		router := gin.New()
		router.Use(BodyStorageCleanup())
		router.Use(OssLogger())
		router.POST("/v1/responses", func(c *gin.Context) {
			c.Set(common.RequestIdKey, "20261202stream01")
			c.Set("username", "bob")
			c.Set("token_name", "stream-key")
			common.SetContextKey(c, constant.ContextKeyChannelModelMapping, map[string]string{})

			bs, err := common.CreateBodyStorage([]byte(`{"model":"gpt-4.1","stream":true}`))
			require.NoError(t, err)
			c.Set(common.KeyBodyStorage, bs)

			model.RecordConsumeLog(c, 12, model.RecordConsumeLogParams{
				TokenName: "stream-key",
				IsStream:  true,
			})

			c.Header("Content-Type", "text/event-stream; charset=utf-8")
			c.Status(http.StatusOK)
			_, _ = c.Writer.WriteString("data: {\"delta\":\"hello\"}\n\n")
			_, _ = c.Writer.WriteString("data: [DONE]\n\n")
		})

		req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var uploaded capturedOssUpload
		select {
		case uploaded = <-uploads:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async OSS stream upload")
		}

		var doc map[string]any
		require.NoError(t, common.Unmarshal(uploaded.data, &doc))
		assert.Equal(t, "newapi_logs/20261202/12/0/20261202stream01.json", uploaded.key)
		assert.Equal(t, `{"model":"gpt-4.1","stream":true}`, doc["request"])
		assert.Equal(t, "", doc["model_mapping"])
		assert.Equal(t, true, doc["is_streaming"])
		assert.Equal(t, "data: {\"delta\":\"hello\"}\n\ndata: [DONE]\n\n", doc["response"])
	})
}

func TestOssPathSanitizationRetryIdempotencyAndLogVisibility(t *testing.T) {
	t.Run("path segment sanitization and object key builder", func(t *testing.T) {
		assert.Equal(t, "_default", common.SanitizeOssPathSegment(""))
		assert.Equal(t, "_default", common.SanitizeOssPathSegment("."))
		assert.Equal(t, "_default", common.SanitizeOssPathSegment(".."))
		assert.Equal(t, "_default", common.SanitizeOssPathSegment("../"))
		assert.Equal(t, "_default", common.SanitizeOssPathSegment("///"))
		assert.Equal(t, "张三user-1.0", common.SanitizeOssPathSegment("张三/user-1.0"))
		assert.Equal(t, "张三_user-1.0", common.SanitizeOssPathSegment("张三_user-1.0"))

		key, ok := common.BuildOssLogObjectKey(42, 7, "20261202req/01")
		require.True(t, ok)
		assert.Equal(t, "newapi_logs/20261202/42/7/20261202req01.json", key)

		// 非正整数 userId / tokenId（例如 Playground 无令牌请求 tokenId=0）统一规范为 0
		key, ok = common.BuildOssLogObjectKey(-3, 0, "20261202req02")
		require.True(t, ok)
		assert.Equal(t, "newapi_logs/20261202/0/0/20261202req02.json", key)

		_, ok = common.BuildOssLogObjectKey(1, 2, "short")
		assert.False(t, ok)
		_, ok = common.BuildOssLogObjectKey(1, 2, "////////")
		assert.False(t, ok)
		_, ok = common.BuildOssLogObjectKey(1, 2, "////////abc")
		assert.False(t, ok)
	})

	t.Run("retry reuses single key and admin_info is stripped for regular users", func(t *testing.T) {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		require.NoError(t, err)
		require.NoError(t, db.AutoMigrate(&model.Log{}, &model.Channel{}))
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(1)

		prevDB := model.DB
		prevLogDB := model.LOG_DB
		prevLogType := common.LogDatabaseType()
		prevLogConsume := common.LogConsumeEnabled
		prevBucket := common.GetOssLogBucket()

		model.DB = db
		model.LOG_DB = db
		common.SetLogDatabaseType(common.DatabaseTypeSQLite)
		common.LogConsumeEnabled = true
		common.ConfigureOssLogBucket("prod-bucket")
		t.Cleanup(func() {
			model.DB = prevDB
			model.LOG_DB = prevLogDB
			common.SetLogDatabaseType(prevLogType)
			common.LogConsumeEnabled = prevLogConsume
			common.ConfigureOssLogBucket(prevBucket)
			assert.NoError(t, sqlDB.Close())
		})

		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(common.RequestIdKey, "20261202retry001")
		c.Set("username", "张三/test")
		c.Set("token_name", "tok/../1")
		common.SetContextKey(c, constant.ContextKeyOssLogEligible, true)

		model.RecordErrorLog(c, 42, 1, "gpt-4o", "tok/../1", "upstream failed", 7, 1, false, "default", nil)
		model.RecordConsumeLog(c, 42, model.RecordConsumeLogParams{
			ChannelId: 2,
			ModelName: "gpt-4o",
			TokenName: "tok/../1",
			TokenId:   7,
			Group:     "default",
			Quota:     200,
		})

		expectedKey := "newapi_logs/20261202/42/7/20261202retry001.json"
		expectedURI := "oss://prod-bucket/" + expectedKey
		assert.Equal(t, expectedKey, common.GetContextKeyString(c, constant.ContextKeyOssLogKey))

		// 验证 RecordOssLogTarget 在入参为 0 时可回退读取 Gin 上下文中的 user_id / token_id
		fallbackRec := httptest.NewRecorder()
		fallbackCtx, _ := gin.CreateTestContext(fallbackRec)
		fallbackCtx.Set(common.RequestIdKey, "20261202fallback1")
		common.SetContextKey(fallbackCtx, constant.ContextKeyOssLogEligible, true)
		common.SetContextKey(fallbackCtx, constant.ContextKeyUserId, 88)
		common.SetContextKey(fallbackCtx, constant.ContextKeyTokenId, 15)
		fbKey, fbURI, fbOK := common.RecordOssLogTarget(fallbackCtx, 0, 0)
		require.True(t, fbOK)
		assert.Equal(t, "newapi_logs/20261202/88/15/20261202fallback1.json", fbKey)
		assert.Equal(t, "oss://prod-bucket/newapi_logs/20261202/88/15/20261202fallback1.json", fbURI)

		allLogs, total, err := model.GetAllLogs(model.LogFilter{RequestId: "20261202retry001"}, 0, 10)
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		require.Len(t, allLogs, 2)

		model.FormatAdminLogs(allLogs)
		for _, entry := range allLogs {
			var parsed map[string]any
			require.NoError(t, common.UnmarshalJsonStr(entry.Other, &parsed))
			adminInfo, ok := parsed["admin_info"].(map[string]any)
			require.True(t, ok, "admin view must preserve admin_info")
			assert.Equal(t, expectedURI, adminInfo["oss_object_uri"])
		}

		userLogs, userTotal, err := model.GetUserLogs(42, model.LogFilter{RequestId: "20261202retry001"}, 0, 10)
		require.NoError(t, err)
		require.Equal(t, int64(2), userTotal)
		require.Len(t, userLogs, 2)
		for _, entry := range userLogs {
			var parsed map[string]any
			require.NoError(t, common.UnmarshalJsonStr(entry.Other, &parsed))
			assert.NotContains(t, parsed, "admin_info", "user view must strip admin_info.oss_object_uri")
		}
	})
}

func TestOssLoggerV2AnalyticsSchemaAndRetryAttempts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevLogConsume := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() {
		common.LogConsumeEnabled = prevLogConsume
	})

	uploads := setupMockOssUploader(t, "analytics-bucket")

	router := gin.New()
	router.Use(OssLogger())
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		_, _ = io.ReadAll(c.Request.Body)
		c.Set(common.RequestIdKey, "20261222retryv201")
		c.Set("username", "alice")
		c.Set("token_name", "prod-key")
		common.SetContextKey(c, constant.ContextKeyUserId, 11)
		common.SetContextKey(c, constant.ContextKeyTokenId, 99)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "vip")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		// 刻意在 Context 中保留旧的首跳渠道信息，验证根层 channel_id/channel_name 严格复用最终 upstream。
		common.SetContextKey(c, constant.ContextKeyChannelId, 8)
		common.SetContextKey(c, constant.ContextKeyChannelName, "vendor-a-primary")
		common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-4o")
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "none")

		trace := common.GetOssLogTrace(c)
		require.NotNil(t, trace)

		base := time.Now().UTC().Add(-2 * time.Second)
		keyIdx0 := 0
		trace.BeginAttempt(common.OssLogAttempt{
			ChannelID:       8,
			ChannelName:     "vendor-a-primary",
			ChannelTag:      "vendor-a",
			ChannelType:     constant.ChannelTypeOpenAI,
			ChannelTypeName: constant.GetChannelTypeName(constant.ChannelTypeOpenAI),
			ChannelGroup:    "vip",
			ChannelPriority: 10,
			ChannelWeight:   5,
			UsingGroup:      "vip",
			IsMultiKey:      true,
			MultiKeyIndex:   &keyIdx0,
			UpstreamModel:   "gpt-4o",
		}, base)
		trace.RecordUpstreamHTTP("https://api.vendor-a.example.com", "HTTP/2.0", http.StatusServiceUnavailable, "req-a-503")
		trace.FinishAttempt(common.OssLogAttemptOutcome{
			FinishedAt:         base.Add(600 * time.Millisecond),
			UpstreamModel:      "gpt-4o",
			FinalRequestFormat: "openai",
			StatusCode:         http.StatusServiceUnavailable,
			Outcome:            "failure",
			ErrorSource:        "upstream",
			ErrorCode:          "service_unavailable",
			ErrorType:          "upstream_error",
			ErrorMessage:       "upstream overloaded",
			Decision:           "retry",
			DecisionReason:     "retry_status_matched",
			DecisionSource:     "global",
			HealthAction:       "key_disable_requested",
		})

		attempt2Start := base.Add(650 * time.Millisecond)
		attempt2TTFT := int64(250)
		attempt2FirstResp := attempt2Start.Add(250 * time.Millisecond)
		attempt2End := attempt2FirstResp.Add(1000 * time.Millisecond)
		keyIdx2 := 2
		trace.BeginAttempt(common.OssLogAttempt{
			ChannelID:       12,
			ChannelName:     "vendor-b-primary",
			ChannelTag:      "vendor-b",
			ChannelType:     constant.ChannelTypeOpenAI,
			ChannelTypeName: constant.GetChannelTypeName(constant.ChannelTypeOpenAI),
			ChannelGroup:    "vip",
			ChannelPriority: 8,
			ChannelWeight:   3,
			UsingGroup:      "vip",
			IsMultiKey:      true,
			MultiKeyIndex:   &keyIdx2,
			UpstreamModel:   "gpt-4o-2024-08-06",
		}, attempt2Start)
		trace.RecordUpstreamHTTP("https://api.vendor-b.example.com", "HTTP/2.0", http.StatusOK, "req-b-200")
		trace.FinishAttempt(common.OssLogAttemptOutcome{
			FinishedAt:         attempt2End,
			TtftMs:             &attempt2TTFT,
			UpstreamModel:      "gpt-4o-2024-08-06",
			ResponseModel:      "gpt-4o-mini",
			ModelMismatch:      true,
			FinalRequestFormat: "openai",
			StatusCode:         http.StatusOK,
			Outcome:            "success",
			Decision:           "success",
			DecisionReason:     "request_completed",
			DecisionSource:     "upstream",
			HealthAction:       "unchanged",
		})

		trace.SetSummary(common.OssLogSummary{
			Outcome:            "success",
			RelayFormat:        "openai",
			FinalRequestFormat: "openai",
			ConversionChain:    []string{"openai"},
			IsModelMapped:      true,
			UpstreamModel:      "gpt-4o-2024-08-06",
			ResponseModel:      "gpt-4o-mini",
			ModelMismatch:      true,
			ReasoningEffort:    "medium",
			FirstResponseTime:  attempt2FirstResp,
			StreamStatus: &common.OssLogStreamStatus{
				Status:         "ok",
				EndReason:      "done",
				ResponseStatus: "completed",
				ErrorCount:     0,
			},
		})
		consumeOther := model.NewLogOther()
		consumeOther.SetPublic("cache_tokens", 500)
		consumeOther.SetPublic("cache_write_tokens", 100)
		consumeOther.SetPublic("cache_creation_tokens_5m", 60)
		consumeOther.SetPublic("cache_creation_tokens_1h", 40)
		consumeOther.SetPublic("billing_source", "wallet")
		consumeOther.SetPublic("model_ratio", 1.25)
		consumeOther.SetPublic("completion_ratio", 4.0)
		consumeOther.SetPublic("group_ratio", 1.0)
		consumeOther.SetAdmin("usage_billing_path", "upstream")
		consumeOther.SetAdmin("billing_model", "gpt-4o-billing")

		model.RecordConsumeLog(c, 11, model.RecordConsumeLogParams{
			ChannelId:        12,
			TokenName:        "prod-key",
			TokenId:          99,
			ModelName:        "gpt-4o",
			PromptTokens:     800,
			CompletionTokens: 120,
			Quota:            1234,
			IsStream:         true,
			Other:            consumeOther,
		})

		c.Header("Content-Type", "text/event-stream; charset=utf-8")
		c.Status(http.StatusOK)
		_, _ = c.Writer.WriteString("data: {\"delta\":\"hi\"}\n\n")
		_, _ = c.Writer.WriteString("data: [DONE]\n\n")
	})

	reqBody := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"ping"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var uploaded capturedOssUpload
	select {
	case uploaded = <-uploads:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async OSS upload")
	}

	var doc struct {
		SchemaVersion int                    `json:"schema_version"`
		ChannelID     int                    `json:"channel_id"`
		ChannelName   string                 `json:"channel_name"`
		Request       string                 `json:"request"`
		IsStreaming   bool                   `json:"is_streaming"`
		Timing        common.OssLogTiming    `json:"timing"`
		Result        common.OssLogResult    `json:"result"`
		Upstream      common.OssLogUpstream  `json:"upstream"`
		Usage         common.OssLogUsage     `json:"usage"`
		Attempts      []common.OssLogAttempt `json:"attempts"`
		BodyMeta      common.OssLogBodyMeta  `json:"body_meta"`
	}
	require.NoError(t, common.Unmarshal(uploaded.data, &doc))

	assert.Equal(t, "newapi_logs/20261222/11/99/20261222retryv201.json", uploaded.key)
	assert.Equal(t, common.OssLogSchemaVersion, doc.SchemaVersion)
	assert.Equal(t, 12, doc.ChannelID)
	assert.Equal(t, "vendor-b-primary", doc.ChannelName)
	assert.True(t, doc.IsStreaming)
	assert.Equal(t, reqBody, doc.Request)

	// Timing assertions: attempt_ttft_ms reflects vendor-b's own TTFT and output_tps uses generation_ms.
	assert.NotEmpty(t, doc.Timing.StartedAt)
	assert.NotEmpty(t, doc.Timing.FinishedAt)
	assert.Equal(t, int64(1250), doc.Timing.UpstreamDurationMs)
	require.NotNil(t, doc.Timing.AttemptTtftMs)
	assert.Equal(t, int64(250), *doc.Timing.AttemptTtftMs)
	require.NotNil(t, doc.Timing.GenerationMs)
	assert.Equal(t, int64(1000), *doc.Timing.GenerationMs)
	require.NotNil(t, doc.Timing.OutputTps)
	assert.Equal(t, 120.0, *doc.Timing.OutputTps)

	// Result assertions.
	assert.Equal(t, "success", doc.Result.Outcome)
	assert.Equal(t, http.StatusOK, doc.Result.HTTPStatus)
	assert.Equal(t, 2, doc.Result.AttemptCount)
	assert.Equal(t, 1, doc.Result.RetryCount)
	require.NotNil(t, doc.Result.StreamStatus)
	assert.Equal(t, "ok", doc.Result.StreamStatus.Status)
	assert.Equal(t, "done", doc.Result.StreamStatus.EndReason)
	assert.Equal(t, "completed", doc.Result.StreamStatus.ResponseStatus)

	// Upstream assertions reflect the final attempt and model mismatch audit.
	assert.Equal(t, 12, doc.Upstream.ChannelID)
	assert.Equal(t, "vendor-b", doc.Upstream.ChannelTag)
	assert.Equal(t, constant.ChannelTypeOpenAI, doc.Upstream.ChannelType)
	assert.Equal(t, "OpenAI", doc.Upstream.ChannelTypeName)
	assert.Equal(t, "https://api.vendor-b.example.com", doc.Upstream.UpstreamOrigin)
	assert.Equal(t, "HTTP/2.0", doc.Upstream.UpstreamProtocol)
	assert.Equal(t, http.StatusOK, doc.Upstream.UpstreamHTTPStatus)
	assert.Equal(t, "req-b-200", doc.Upstream.UpstreamRequestID)
	assert.True(t, doc.Upstream.IsMultiKey)
	require.NotNil(t, doc.Upstream.MultiKeyIndex)
	assert.Equal(t, 2, *doc.Upstream.MultiKeyIndex)
	assert.Equal(t, []string{"openai"}, doc.Upstream.ConversionChain)
	assert.True(t, doc.Upstream.IsModelMapped)
	assert.Equal(t, "gpt-4o-2024-08-06", doc.Upstream.UpstreamModel)
	assert.Equal(t, "gpt-4o-mini", doc.Upstream.ResponseModel)
	assert.True(t, doc.Upstream.ModelMismatch)
	assert.Equal(t, "medium", doc.Upstream.ReasoningEffort)

	// Usage assertions (extracted automatically from RecordConsumeLogParams + LogOther without modifying service billing code).
	assert.Equal(t, 800, doc.Usage.PromptTokens)
	assert.Equal(t, 120, doc.Usage.CompletionTokens)
	assert.Equal(t, 920, doc.Usage.TotalTokens)
	assert.Equal(t, 500, doc.Usage.CacheReadTokens)
	assert.Equal(t, 100, doc.Usage.CacheCreationTokens)
	assert.Equal(t, 60, doc.Usage.CacheCreationTokens5m)
	assert.Equal(t, 40, doc.Usage.CacheCreationTokens1h)
	assert.Equal(t, "openai", doc.Usage.UsageSemantic)
	assert.Equal(t, "upstream", doc.Usage.UsageBillingPath)
	assert.False(t, doc.Usage.UpstreamUsageMissing)
	assert.Equal(t, 1234, doc.Usage.Quota)
	assert.Equal(t, "wallet", doc.Usage.BillingSource)
	assert.Equal(t, "gpt-4o-billing", doc.Usage.BillingModel)
	assert.Equal(t, 1.25, doc.Usage.ModelRatio)
	assert.Equal(t, 4.0, doc.Usage.CompletionRatio)

	// Attempts preserve both the failed vendor-a attempt and the successful vendor-b attempt.
	require.Len(t, doc.Attempts, 2)
	assert.Equal(t, 1, doc.Attempts[0].Attempt)
	assert.Equal(t, 8, doc.Attempts[0].ChannelID)
	assert.Equal(t, "vendor-a", doc.Attempts[0].ChannelTag)
	assert.Equal(t, http.StatusServiceUnavailable, doc.Attempts[0].UpstreamHTTPStatus)
	assert.Equal(t, "req-a-503", doc.Attempts[0].UpstreamRequestID)
	assert.Equal(t, int64(600), doc.Attempts[0].DurationMs)
	assert.Nil(t, doc.Attempts[0].TtftMs)
	assert.Equal(t, "failure", doc.Attempts[0].Outcome)
	assert.Equal(t, "upstream", doc.Attempts[0].ErrorSource)
	assert.Equal(t, "retry", doc.Attempts[0].Decision)
	assert.Equal(t, "key_disable_requested", doc.Attempts[0].HealthAction)

	assert.Equal(t, 2, doc.Attempts[1].Attempt)
	assert.Equal(t, 12, doc.Attempts[1].ChannelID)
	assert.Equal(t, "vendor-b", doc.Attempts[1].ChannelTag)
	assert.Equal(t, http.StatusOK, doc.Attempts[1].UpstreamHTTPStatus)
	assert.Equal(t, "req-b-200", doc.Attempts[1].UpstreamRequestID)
	assert.Equal(t, int64(1250), doc.Attempts[1].DurationMs)
	assert.Equal(t, "success", doc.Attempts[1].Decision)

	// Body meta assertions.
	assert.Equal(t, int64(len(reqBody)), doc.BodyMeta.RequestBytes)
	assert.False(t, doc.BodyMeta.RequestTruncated)
	assert.False(t, doc.BodyMeta.ResponseTruncated)
	assert.Equal(t, 2, doc.BodyMeta.ResponseWriteCount)
	assert.Equal(t, "text/event-stream; charset=utf-8", doc.BodyMeta.ResponseContentType)
}

func TestOssLoggerBodyTruncationAndHelpers(t *testing.T) {
	t.Run("ExtractUpstreamRequestID prioritizes vendor headers", func(t *testing.T) {
		h := http.Header{}
		h.Set("X-Tt-Logid", "tt-1")
		assert.Equal(t, "tt-1", common.ExtractUpstreamRequestID(h))

		h.Set("Request-Id", "anthropic-1")
		assert.Equal(t, "anthropic-1", common.ExtractUpstreamRequestID(h))

		h.Set("X-Request-Id", "openai-1")
		assert.Equal(t, "openai-1", common.ExtractUpstreamRequestID(h))

		h.Set(common.RequestIdKey, "oneapi-1")
		assert.Equal(t, "oneapi-1", common.ExtractUpstreamRequestID(h))
	})

	t.Run("TruncateOssErrorMessage preserves valid UTF-8 runes", func(t *testing.T) {
		short := "上游返回 503 错误"
		assert.Equal(t, short, common.TruncateOssErrorMessage(short))

		long := strings.Repeat("错", 1100)
		truncated := common.TruncateOssErrorMessage(long)
		assert.True(t, strings.HasSuffix(truncated, "...(truncated)"))
		assert.Equal(t, 1024+len([]rune("...(truncated)")), len([]rune(truncated)))
	})

	t.Run("body_meta tracks true byte counts and truncation flags", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		prevLimit := maxOssLogBodyBytes
		prevLogConsume := common.LogConsumeEnabled
		maxOssLogBodyBytes = 16
		common.LogConsumeEnabled = false
		t.Cleanup(func() {
			maxOssLogBodyBytes = prevLimit
			common.LogConsumeEnabled = prevLogConsume
		})

		uploads := setupMockOssUploader(t, "trunc-bucket")
		router := gin.New()
		router.Use(OssLogger())
		router.POST("/v1/chat/completions", func(c *gin.Context) {
			_, _ = io.ReadAll(c.Request.Body)
			c.Set(common.RequestIdKey, "20261222trunc001")
			c.Set("username", "bob")
			c.Set("token_name", "tok")
			model.RecordConsumeLog(c, 5, model.RecordConsumeLogParams{TokenName: "tok", ModelName: "gpt-4o"})
			c.Data(http.StatusOK, "application/json", []byte(`{"id":"chatcmpl-very-long-response-body"}`))
		})

		rawReq := `{"model":"gpt-4o","messages":[{"role":"user","content":"long"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(rawReq))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var uploaded capturedOssUpload
		select {
		case uploaded = <-uploads:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async OSS upload")
		}

		var doc struct {
			Request  string                `json:"request"`
			Response any                   `json:"response"`
			BodyMeta common.OssLogBodyMeta `json:"body_meta"`
		}
		require.NoError(t, common.Unmarshal(uploaded.data, &doc))
		assert.Equal(t, rawReq[:16], doc.Request)
		assert.Equal(t, `{"id":"chatcmpl-`, doc.Response)
		assert.Equal(t, int64(len(rawReq)), doc.BodyMeta.RequestBytes)
		assert.Equal(t, int64(len(`{"id":"chatcmpl-very-long-response-body"}`)), doc.BodyMeta.ResponseBytes)
		assert.True(t, doc.BodyMeta.RequestTruncated)
		assert.True(t, doc.BodyMeta.ResponseTruncated)
	})
}
