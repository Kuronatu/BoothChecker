package storage

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Kuronatu/BoothChecker/internal/config"
)

type Uploader interface {
	UploadHTML(ctx context.Context, filePath, objectKey string) (publicURL string, err error)
}

type S3Uploader struct {
	client          *s3.Client
	bucketName      string
	bucketAccessURL string
}

func NewS3Uploader(ctx context.Context, cfg *config.S3Config) (*S3Uploader, error) {
	if cfg == nil {
		return nil, nil
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "apac"
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(
		ctx,
		awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			cfg.AccessKeyID,
			cfg.SecretAccessKey,
			"",
		)),
	)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if strings.TrimSpace(cfg.EndpointURL) != "" {
			o.BaseEndpoint = aws.String(cfg.EndpointURL)
			o.UsePathStyle = true
		}
	})

	accessHost := strings.TrimSpace(cfg.BucketAccessURL)
	accessHost = strings.TrimPrefix(accessHost, "https://")
	accessHost = strings.TrimPrefix(accessHost, "http://")
	accessHost = strings.TrimRight(accessHost, "/")

	return &S3Uploader{
		client:          client,
		bucketName:      cfg.BucketName,
		bucketAccessURL: accessHost,
	}, nil
}

func (u *S3Uploader) UploadHTML(ctx context.Context, filePath, objectKey string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	key := strings.TrimLeft(objectKey, "/")
	_, err = u.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(u.bucketName),
		Key:         aws.String(key),
		Body:        f,
		ContentType: aws.String("text/html"),
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("https://%s/%s", u.bucketAccessURL, key), nil
}
