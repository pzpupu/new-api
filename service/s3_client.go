package service

import (
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3ClientConfig 定义标准 Amazon S3 协议客户端的连接参数。
// 同时兼容原生 AWS S3（Endpoint 留空、UsePathStyle=false）、阿里云 OSS S3 兼容模式
// （填写 OSS Endpoint、UsePathStyle=false）以及 MinIO 等路径风格存储（UsePathStyle=true）。
type S3ClientConfig struct {
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	Endpoint        string
	UsePathStyle    bool
}

// BuildS3Options 按标准 Amazon S3 协议构造 aws-sdk-go-v2 的 s3.Options。
// 显式将请求/响应校验和设为 WhenRequired 并抑制缺失校验和告警，避免对阿里云 OSS、R2 等
// S3 兼容存储写入时触发 aws-chunked / CRC32 校验不兼容，同时与原生 AWS S3 完全一致。
func BuildS3Options(cfg S3ClientConfig) (s3.Options, error) {
	region, _ := strings.CutPrefix(strings.TrimSpace(cfg.Region), "oss-")
	ak := strings.TrimSpace(cfg.AccessKeyID)
	sk := strings.TrimSpace(cfg.SecretAccessKey)
	endpoint := strings.TrimSpace(cfg.Endpoint)

	if region == "" || ak == "" || sk == "" {
		return s3.Options{}, errors.New("S3 storage not configured: region, access key ID, and secret access key are required")
	}

	opts := s3.Options{
		Region:                     region,
		Credentials:                aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(ak, sk, "")),
		UsePathStyle:               cfg.UsePathStyle,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		DisableLogOutputChecksumValidationSkipped: true,
	}
	if endpoint != "" {
		opts.BaseEndpoint = aws.String(endpoint)
	}
	return opts, nil
}
