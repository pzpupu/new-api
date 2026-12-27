package service

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDailyOverviewKey(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		wantOk   bool
		wantDate string
	}{
		{"valid", "daily-overview/2026-07-15.json", true, "2026-07-15"},
		{"wrong prefix", "overview/2026-07-15.json", false, ""},
		{"user report prefix", "user-reports/12/34/2026-07-15.json", false, ""},
		{"nested segment", "daily-overview/sub/2026-07-15.json", false, ""},
		{"no json suffix", "daily-overview/2026-07-15.txt", false, ""},
		{"bad date short", "daily-overview/2026-7-1.json", false, ""},
		{"empty date", "daily-overview/.json", false, ""},
		{"path traversal", "daily-overview/../etc.json", false, ""},
		{"prefix dir only", "daily-overview/", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			date, ok := parseDailyOverviewKey(tc.key)
			require.Equal(t, tc.wantOk, ok)
			if tc.wantOk {
				assert.Equal(t, tc.wantDate, date)
			}
		})
	}
}

func TestListAndGetDailyOverview(t *testing.T) {
	ts := time.Date(2026, 12, 27, 2, 35, 0, 0, time.UTC)
	store := &fakeReportObjectStore{
		listFn: func(_ context.Context, req *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
			assert.Equal(t, "mp-llm-proxy-log-analysis", aws.ToString(req.Bucket))
			assert.Equal(t, "daily-overview/", aws.ToString(req.Prefix))
			return &s3.ListObjectsV2Output{
				Contents: []s3types.Object{
					{Key: aws.String("daily-overview/2026-12-26.json"), Size: aws.Int64(512), LastModified: &ts},
					{Key: aws.String("daily-overview/2026-12-27.json"), Size: aws.Int64(768), LastModified: &ts},
					{Key: aws.String("daily-overview/nested/2026-12-28.json"), Size: aws.Int64(64)},
				},
			}, nil
		},
		getFn: func(_ context.Context, req *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
			switch aws.ToString(req.Key) {
			case "daily-overview/2026-12-26.json":
				return &s3.GetObjectOutput{
					Body: io.NopCloser(strings.NewReader(`{"date":"2026-12-26","users":[]}`)),
				}, nil
			default:
				return nil, &s3types.NoSuchKey{}
			}
		},
	}
	useFakeReportStore(t, "mp-llm-proxy-log-analysis", store)

	entries, err := ListDailyOverviewDates(context.Background())
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "2026-12-27", entries[0].Date)
	assert.Equal(t, int64(768), entries[0].Size)
	assert.Equal(t, "2026-12-26", entries[1].Date)

	raw, err := GetDailyOverview(context.Background(), "2026-12-26")
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"date":"2026-12-26"`)

	_, err = GetDailyOverview(context.Background(), "2026-12-25")
	require.ErrorIs(t, err, ErrUserReportNotFound)
}
