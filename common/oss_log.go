package common

import (
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

const ossLogKeyPrefix = "newapi_logs"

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

// BuildOssLogObjectKey 根据用户名、请求 ID 与令牌名称构造规范化的 OSS Object Key：
// newapi_logs/{username}/{YYYYMMDD}/{token_name}/{request_id}.json。
// 要求 requestId 至少包含 8 个字符；若清理后的 requestId 退化为 "_default" 则返回 false。
func BuildOssLogObjectKey(username, requestId, tokenName string) (string, bool) {
	requestIdRunes := []rune(requestId)
	if len(requestIdRunes) < 8 {
		return "", false
	}
	datePart := SanitizeOssPathSegment(string(requestIdRunes[:8]))
	safeRequestId := SanitizeOssPathSegment(requestId)
	if safeRequestId == "_default" {
		return "", false
	}
	key := fmt.Sprintf(
		"%s/%s/%s/%s/%s.json",
		ossLogKeyPrefix,
		SanitizeOssPathSegment(username),
		datePart,
		SanitizeOssPathSegment(tokenName),
		safeRequestId,
	)
	return key, true
}

// RecordOssLogTarget 为具备 OSS 记录资格的请求生成并绑定唯一的 OSS Object Key 与 URI（oss://{bucket}/{key}）。
// 若请求已在同一生命周期内的前次错误日志写入阶段绑定过 Key（渠道重试场景），直接复用既有 Key 以保证幂等。
func RecordOssLogTarget(c *gin.Context, username, tokenName string) (ossKey string, ossURI string, ok bool) {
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
	if username == "" {
		username = GetContextKeyString(c, constant.ContextKeyUserName)
	}
	if tokenName == "" {
		tokenName = c.GetString("token_name")
	}
	requestId := c.GetString(RequestIdKey)
	key, built := BuildOssLogObjectKey(username, requestId, tokenName)
	if !built {
		return "", "", false
	}
	SetContextKey(c, constant.ContextKeyOssLogKey, key)
	return key, "oss://" + bucket + "/" + key, true
}
