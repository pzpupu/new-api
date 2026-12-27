package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeReportObjectStore struct {
	listFn func(ctx context.Context, req *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error)
	getFn  func(ctx context.Context, req *s3.GetObjectInput) (*s3.GetObjectOutput, error)
}

func (f *fakeReportObjectStore) ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return f.listFn(ctx, params)
}

func (f *fakeReportObjectStore) GetObject(ctx context.Context, params *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return f.getFn(ctx, params)
}

type fakeHTTPStatusErr struct {
	code int
}

func (e fakeHTTPStatusErr) Error() string       { return "http error" }
func (e fakeHTTPStatusErr) HTTPStatusCode() int { return e.code }

func useFakeReportStore(t *testing.T, bucket string, store reportObjectStore) {
	t.Helper()
	prevClient := userReportClient
	prevBucket := userReportBucket
	prevErr := userReportInitErr
	t.Cleanup(func() {
		userReportOnce = sync.Once{}
		userReportClient = prevClient
		userReportBucket = prevBucket
		userReportInitErr = prevErr
	})
	userReportOnce = sync.Once{}
	userReportOnce.Do(func() {
		userReportClient = store
		userReportBucket = bucket
		userReportInitErr = nil
	})
}

func TestParseUserReportKey(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		wantOk   bool
		wantTok  int
		wantDate string
	}{
		{"valid", "user-reports/12/34/2026-07-15.json", true, 34, "2026-07-15"},
		{"wrong prefix", "reports/12/34/2026-07-15.json", false, 0, ""},
		{"missing segment", "user-reports/12/2026-07-15.json", false, 0, ""},
		{"extra segment", "user-reports/12/34/sub/2026-07-15.json", false, 0, ""},
		{"non-int token", "user-reports/12/abc/2026-07-15.json", false, 0, ""},
		{"no json suffix", "user-reports/12/34/2026-07-15.txt", false, 0, ""},
		{"bad date short", "user-reports/12/34/2026-7-1.json", false, 0, ""},
		{"empty date", "user-reports/12/34/.json", false, 0, ""},
		{"path traversal", "user-reports/12/34/../../etc.json", false, 0, ""},
		{"prefix dir only", "user-reports/12/34/", false, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := parseUserReportKey(tc.key)
			require.Equal(t, tc.wantOk, ok)
			if tc.wantOk {
				assert.Equal(t, tc.wantTok, entry.TokenId)
				assert.Equal(t, tc.wantDate, entry.Date)
				assert.Equal(t, tc.key, entry.Key)
			}
		})
	}
}

// date 是拼接 S3 key 前唯一的用户可控字符串，这里锁住它只接受严格 YYYY-MM-DD，
// 拒绝任何可能导致路径穿越 / 非法 key 的输入。
func TestUserReportDateValidation(t *testing.T) {
	valid := []string{"2026-07-15", "2000-01-01", "1999-12-31"}
	for _, d := range valid {
		assert.Truef(t, userReportDateRe.MatchString(d), "expected valid date: %q", d)
	}

	invalid := []string{
		"", "2026-7-1", "2026/07/15", "../../etc", "2026-07-15/x",
		"2026-07-15.json", "abcd-ef-gh", "20260715", " 2026-07-15", "2026-07-15 ",
	}
	for _, d := range invalid {
		assert.Falsef(t, userReportDateRe.MatchString(d), "expected invalid date: %q", d)
	}
}

func TestLoadUserReportS3Config(t *testing.T) {
	t.Run("aliyun OSS S3-compatible mode uses virtual-hosted style and WhenRequired checksums", func(t *testing.T) {
		t.Setenv("S3_REPORT_BUCKET", "")
		t.Setenv("S3_BUCKET", "")
		t.Setenv("S3_REGION", "oss-ap-northeast-2")
		t.Setenv("S3_ACCESS_KEY_ID", "test-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "test-sk")
		t.Setenv("S3_ENDPOINT", "https://oss-ap-northeast-2-internal.aliyuncs.com")
		t.Setenv("S3_USE_PATH_STYLE", "")

		opts, bucket, err := loadUserReportS3Config()
		require.NoError(t, err)
		assert.Equal(t, defaultUserReportBucket, bucket)
		assert.Equal(t, "ap-northeast-2", opts.Region)
		require.NotNil(t, opts.BaseEndpoint)
		assert.Equal(t, "https://oss-ap-northeast-2-internal.aliyuncs.com", *opts.BaseEndpoint)
		assert.False(t, opts.UsePathStyle)
		assert.Equal(t, aws.RequestChecksumCalculationWhenRequired, opts.RequestChecksumCalculation)
		assert.Equal(t, aws.ResponseChecksumValidationWhenRequired, opts.ResponseChecksumValidation)
		assert.True(t, opts.DisableLogOutputChecksumValidationSkipped)
	})

	t.Run("native AWS S3 mode omits BaseEndpoint and respects S3_REPORT_BUCKET over S3_BUCKET", func(t *testing.T) {
		t.Setenv("S3_REPORT_BUCKET", "aws-reports-bucket")
		t.Setenv("S3_BUCKET", "legacy-bucket")
		t.Setenv("S3_REGION", "ap-southeast-2")
		t.Setenv("S3_ACCESS_KEY_ID", "aws-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "aws-sk")
		t.Setenv("S3_ENDPOINT", "")
		t.Setenv("S3_USE_PATH_STYLE", "false")

		opts, bucket, err := loadUserReportS3Config()
		require.NoError(t, err)
		assert.Equal(t, "aws-reports-bucket", bucket)
		assert.Equal(t, "ap-southeast-2", opts.Region)
		assert.Nil(t, opts.BaseEndpoint)
		assert.False(t, opts.UsePathStyle)
	})

	t.Run("fallback to S3_BUCKET and optional path-style for MinIO", func(t *testing.T) {
		t.Setenv("S3_REPORT_BUCKET", "")
		t.Setenv("S3_BUCKET", "minio-reports")
		t.Setenv("S3_REGION", "us-east-1")
		t.Setenv("S3_ACCESS_KEY_ID", "minio-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "minio-sk")
		t.Setenv("S3_ENDPOINT", "http://127.0.0.1:9000")
		t.Setenv("S3_USE_PATH_STYLE", "true")

		opts, bucket, err := loadUserReportS3Config()
		require.NoError(t, err)
		assert.Equal(t, "minio-reports", bucket)
		assert.True(t, opts.UsePathStyle)
		require.NotNil(t, opts.BaseEndpoint)
		assert.Equal(t, "http://127.0.0.1:9000", *opts.BaseEndpoint)
	})

	t.Run("missing credentials or region fails", func(t *testing.T) {
		t.Setenv("S3_REGION", "")
		t.Setenv("S3_ACCESS_KEY_ID", "test-ak")
		t.Setenv("S3_SECRET_ACCESS_KEY", "test-sk")

		_, _, err := loadUserReportS3Config()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "S3_REGION")
	})
}

func TestListAndGetUserReport(t *testing.T) {
	ts := time.Date(2026, 12, 27, 2, 30, 0, 0, time.UTC)
	var pages int
	store := &fakeReportObjectStore{
		listFn: func(_ context.Context, req *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
			assert.Equal(t, "mp-llm-proxy-log-analysis", aws.ToString(req.Bucket))
			assert.Equal(t, "user-reports/42/", aws.ToString(req.Prefix))
			pages++
			if pages == 1 {
				assert.Nil(t, req.ContinuationToken)
				return &s3.ListObjectsV2Output{
					IsTruncated:           aws.Bool(true),
					NextContinuationToken: aws.String("page-2"),
					Contents: []s3types.Object{
						{Key: aws.String("user-reports/42/20/2026-12-26.json"), Size: aws.Int64(120), LastModified: &ts},
						{Key: aws.String("user-reports/42/bad/2026-12-26.json"), Size: aws.Int64(10)},
					},
				}, nil
			}
			assert.Equal(t, "page-2", aws.ToString(req.ContinuationToken))
			return &s3.ListObjectsV2Output{
				IsTruncated: aws.Bool(false),
				Contents: []s3types.Object{
					{Key: aws.String("user-reports/42/10/2026-12-26.json"), Size: aws.Int64(200), LastModified: &ts},
					{Key: aws.String("user-reports/42/10/2026-12-27.json"), Size: aws.Int64(300), LastModified: &ts},
				},
			}, nil
		},
		getFn: func(_ context.Context, req *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
			assert.Equal(t, "mp-llm-proxy-log-analysis", aws.ToString(req.Bucket))
			switch aws.ToString(req.Key) {
			case "user-reports/42/10/2026-12-26.json":
				return &s3.GetObjectOutput{
					Body: io.NopCloser(strings.NewReader(`{"version":"1.0","usage":{"total_requests":3},"task_types":["coding"],"insights":["ok"]}`)),
				}, nil
			case "user-reports/42/10/2026-12-25.json":
				return nil, &s3types.NoSuchKey{}
			case "user-reports/42/10/2026-12-22.json":
				return nil, fakeHTTPStatusErr{code: http.StatusNotFound}
			case "user-reports/42/10/2026-12-24.json":
				return &s3.GetObjectOutput{
					Body: io.NopCloser(strings.NewReader(`not-json`)),
				}, nil
			case "user-reports/42/10/2026-12-23.json":
				return &s3.GetObjectOutput{
					Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), maxUserReportBytes+1))),
				}, nil
			default:
				return nil, errors.New("unexpected key")
			}
		},
	}
	useFakeReportStore(t, "mp-llm-proxy-log-analysis", store)

	entries, err := ListUserReports(context.Background(), 42)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	assert.Equal(t, 2, pages)
	assert.Equal(t, "2026-12-27", entries[0].Date)
	assert.Equal(t, 10, entries[0].TokenId)
	assert.Equal(t, "2026-12-26", entries[1].Date)
	assert.Equal(t, 10, entries[1].TokenId)
	assert.Equal(t, "2026-12-26", entries[2].Date)
	assert.Equal(t, 20, entries[2].TokenId)
	assert.Equal(t, ts.Unix(), entries[0].LastModified)

	raw, err := GetUserReport(context.Background(), 42, 10, "2026-12-26")
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"total_requests":3`)

	_, err = GetUserReport(context.Background(), 42, 10, "2026-12-25")
	require.ErrorIs(t, err, ErrUserReportNotFound)

	_, err = GetUserReport(context.Background(), 42, 10, "2026-12-22")
	require.ErrorIs(t, err, ErrUserReportNotFound)

	_, err = GetUserReport(context.Background(), 42, 10, "2026-12-24")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not valid JSON")

	_, err = GetUserReport(context.Background(), 42, 10, "2026-12-23")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum size")

	_, err = GetUserReport(context.Background(), 42, 10, "../bad")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid date format")
}
