package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// 用户使用总结报告存储在标准 S3 兼容对象存储（当前指向阿里云 OSS 报告桶 mp-llm-proxy-log-analysis，
// 后续迁回 AWS S3 时只需切换 S3_* 环境变量并留空 S3_ENDPOINT），
// key 形如 user-reports/{user_id}/{token_id}/{date}.json，由外部离线分析任务生成写入，
// 本模块仅负责只读拉取。
const (
	defaultUserReportBucket = "mp-llm-proxy-log-analysis"
	userReportKeyPrefix     = "user-reports/"
	// 单个报告对象的读取上限，防止异常超大对象打爆内存。报告是聚合 JSON，正常很小。
	maxUserReportBytes = 5 << 20 // 5MB
)

// ErrUserReportNotFound 表示对应的报告对象在 S3 存储中不存在。
var ErrUserReportNotFound = errors.New("user report not found")

// date 必须严格是 YYYY-MM-DD，作为拼接 S3 key 前唯一的用户可控字符串，
// 用它挡住任何路径穿越 / 非法 key。
var userReportDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// reportObjectStore 抽象报告桶的只读 S3 对象操作，便于生产直连 *s3.Client 与单测注入替身。
type reportObjectStore interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

var (
	userReportOnce    sync.Once
	userReportClient  reportObjectStore
	userReportBucket  string
	userReportInitErr error
)

// loadUserReportS3Config 从统一 S3_* 环境变量加载报告桶名称与标准 S3 客户端配置。
// 桶名优先取 S3_REPORT_BUCKET，其次回退兼容 S3_BUCKET，未设置时默认 mp-llm-proxy-log-analysis；
// S3_USE_PATH_STYLE 默认 false（Virtual-Hosted-Style，同时兼容 AWS S3 与阿里云 OSS）。
func loadUserReportS3Config() (s3.Options, string, error) {
	bucket := strings.TrimSpace(os.Getenv("S3_REPORT_BUCKET"))
	if bucket == "" {
		bucket = strings.TrimSpace(os.Getenv("S3_BUCKET"))
	}
	if bucket == "" {
		bucket = defaultUserReportBucket
	}

	opts, err := BuildS3Options(S3ClientConfig{
		Region:          os.Getenv("S3_REGION"),
		AccessKeyID:     os.Getenv("S3_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("S3_SECRET_ACCESS_KEY"),
		Endpoint:        os.Getenv("S3_ENDPOINT"),
		UsePathStyle:    strings.EqualFold(strings.TrimSpace(os.Getenv("S3_USE_PATH_STYLE")), "true"),
	})
	if err != nil {
		return s3.Options{}, "", errors.New("user report S3 storage not configured: S3_REGION / S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY are required")
	}
	return opts, bucket, nil
}

// initUserReportClient 懒加载标准 S3 协议报告桶只读客户端。
func initUserReportClient() {
	userReportOnce.Do(func() {
		opts, bucket, err := loadUserReportS3Config()
		if err != nil {
			userReportInitErr = err
			return
		}
		userReportClient = s3.New(opts)
		userReportBucket = bucket
	})
}

// UserReportEntry 描述一份可用的报告（列表项），不含正文。
type UserReportEntry struct {
	TokenId int `json:"token_id"`
	// TokenName 由 controller 从 Token 模型解析填充（已删除的 token 留空）。
	TokenName    string `json:"token_name"`
	Date         string `json:"date"`
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	LastModified int64  `json:"last_modified"`
}

// ListUserReports 列出某个用户在 S3 报告桶中已有的全部报告，按日期倒序（最新在前），同日按 token_id 升序。
func ListUserReports(ctx context.Context, userId int) ([]UserReportEntry, error) {
	initUserReportClient()
	if userReportInitErr != nil {
		return nil, userReportInitErr
	}

	prefix := fmt.Sprintf("%s%d/", userReportKeyPrefix, userId)
	var entries []UserReportEntry
	var continuationToken *string
	// 全量列出该用户对象；单用户量级（token 数 × 天数）很小。
	// 若未来单用户报告数达到很大规模，再加服务端分页。
	for {
		out, err := userReportClient.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(userReportBucket),
			Prefix:            aws.String(prefix),
			ContinuationToken: continuationToken,
		})
		if err != nil {
			return nil, err
		}
		for _, obj := range out.Contents {
			if obj.Key == nil {
				continue
			}
			entry, ok := parseUserReportKey(*obj.Key)
			if !ok {
				continue
			}
			if obj.Size != nil {
				entry.Size = *obj.Size
			}
			if obj.LastModified != nil {
				entry.LastModified = obj.LastModified.Unix()
			}
			entries = append(entries, entry)
		}
		if out.IsTruncated != nil && *out.IsTruncated && out.NextContinuationToken != nil && *out.NextContinuationToken != "" {
			continuationToken = out.NextContinuationToken
			continue
		}
		break
	}

	slices.SortFunc(entries, func(a, b UserReportEntry) int {
		if c := cmp.Compare(b.Date, a.Date); c != 0 {
			return c
		}
		return cmp.Compare(a.TokenId, b.TokenId)
	})
	return entries, nil
}

// GetUserReport 拉取指定用户 / token / 日期的报告正文，原样透传 JSON。
// 对象不存在时返回 ErrUserReportNotFound；date 非严格 YYYY-MM-DD 或正文超过 5MB / 非合法 JSON 时返回错误。
func GetUserReport(ctx context.Context, userId, tokenId int, date string) (json.RawMessage, error) {
	initUserReportClient()
	if userReportInitErr != nil {
		return nil, userReportInitErr
	}
	if !userReportDateRe.MatchString(date) {
		return nil, errors.New("invalid date format, expected YYYY-MM-DD")
	}

	key := fmt.Sprintf("%s%d/%d/%s.json", userReportKeyPrefix, userId, tokenId, date)
	out, err := userReportClient.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(userReportBucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrUserReportNotFound
		}
		return nil, err
	}
	defer out.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(out.Body, maxUserReportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxUserReportBytes {
		return nil, fmt.Errorf("report content exceeds maximum size of %d bytes", maxUserReportBytes)
	}
	// 通过项目统一 JSON wrapper 校验合法性，避免把坏数据塞进响应导致序列化失败。
	var probe any
	if err := common.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("report content is not valid JSON: %w", err)
	}
	return json.RawMessage(raw), nil
}

// parseUserReportKey 解析 user-reports/{userId}/{tokenId}/{date}.json，
// 无法匹配预期结构的 key 返回 ok=false（会被跳过）。
func parseUserReportKey(key string) (UserReportEntry, bool) {
	rest, ok := strings.CutPrefix(key, userReportKeyPrefix)
	if !ok {
		return UserReportEntry{}, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return UserReportEntry{}, false
	}
	tokenId, err := strconv.Atoi(parts[1])
	if err != nil {
		return UserReportEntry{}, false
	}
	date, ok := strings.CutSuffix(parts[2], ".json")
	if !ok || !userReportDateRe.MatchString(date) {
		return UserReportEntry{}, false
	}
	return UserReportEntry{TokenId: tokenId, Date: date, Key: key}, true
}

// isS3NotFound 判断 S3 SDK 返回的错误是否为对象不存在（NoSuchKey 或 HTTP 404）。
func isS3NotFound(err error) bool {
	var nsk *s3types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var httpErr interface{ HTTPStatusCode() int }
	return errors.As(err, &httpErr) && httpErr.HTTPStatusCode() == http.StatusNotFound
}
