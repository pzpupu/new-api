package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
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

func TestBuildOssClientConfig(t *testing.T) {
	t.Run("public access mode", func(t *testing.T) {
		cfg := buildOssClientConfig("ak", "sk", "cn-hangzhou", false)
		require.NotNil(t, cfg.Region)
		assert.Equal(t, "cn-hangzhou", *cfg.Region)
		assert.Nil(t, cfg.Endpoint)
		assert.Nil(t, cfg.UseInternalEndpoint)
	})

	t.Run("internal access mode", func(t *testing.T) {
		cfg := buildOssClientConfig("ak", "sk", "cn-hangzhou", true)
		require.NotNil(t, cfg.Region)
		assert.Equal(t, "cn-hangzhou", *cfg.Region)
		assert.Nil(t, cfg.Endpoint)
		require.NotNil(t, cfg.UseInternalEndpoint)
		assert.True(t, *cfg.UseInternalEndpoint)
	})

	t.Run("OssInit no-op when OSS_BUCKET is unset and enables when configured", func(t *testing.T) {
		prevBucket := common.GetOssLogBucket()
		prevUploader := currentOssUploader.Load()
		t.Cleanup(func() {
			currentOssUploader.Store(prevUploader)
			common.ConfigureOssLogBucket(prevBucket)
		})

		currentOssUploader.Store(nil)
		common.ConfigureOssLogBucket("")
		t.Setenv("OSS_BUCKET", "")
		OssInit()
		assert.Nil(t, currentOssUploader.Load())
		assert.Empty(t, common.GetOssLogBucket())

		t.Setenv("OSS_BUCKET", "my-bucket")
		t.Setenv("OSS_REGION", "oss-cn-shanghai")
		t.Setenv("OSS_ACCESS_KEY_ID", "test-ak")
		t.Setenv("OSS_ACCESS_KEY_SECRET", "test-sk")
		t.Setenv("OSS_INTERNAL", "true")
		OssInit()
		assert.NotNil(t, currentOssUploader.Load())
		assert.Equal(t, "my-bucket", common.GetOssLogBucket())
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
		assert.Equal(t, "newapi_logs/alice/20261202/prod-key/20261202gzipreq01.json", uploaded.key)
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

		key, ok := common.BuildOssLogObjectKey("张三/u1", "20261202req/01", "tok/../a")
		require.True(t, ok)
		assert.Equal(t, "newapi_logs/张三u1/20261202/tok..a/20261202req01.json", key)

		_, ok = common.BuildOssLogObjectKey("alice", "short", "tok")
		assert.False(t, ok)
		_, ok = common.BuildOssLogObjectKey("alice", "////////", "tok")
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

		expectedKey := "newapi_logs/张三test/20261202/tok..1/20261202retry001.json"
		expectedURI := "oss://prod-bucket/" + expectedKey
		assert.Equal(t, expectedKey, common.GetContextKeyString(c, constant.ContextKeyOssLogKey))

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
