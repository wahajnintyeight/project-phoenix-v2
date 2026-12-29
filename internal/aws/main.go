package aws

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"mime"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/joho/godotenv"
)

type S3Service struct {
	client     *s3.Client
	bucketName string
	region     string
	baseUrl    string
}

// UploadFileStream uploads a stream to S3 and returns a presigned URL with TTL
func (s *S3Service) UploadFileStream(
    ctx context.Context,
    key string,
    body io.Reader,
    mimeType string,
    ttlMinutes int,
) (presignedUrl string, err error) {
    log.Printf(" Uploading (stream) to S3: s3://%s/%s", s.bucketName, key)

    _, err = s.client.PutObject(ctx, &s3.PutObjectInput{
        Bucket:      aws.String(s.bucketName),
        Key:         aws.String(key),
        Body:        body,
        ContentType: aws.String(mimeType),
        Metadata: map[string]string{
            "uploadTime": time.Now().UTC().Format(time.RFC3339),
        },
    })
    if err != nil {
        return "", fmt.Errorf("failed to upload stream to S3: %v", err)
    }

    presignedUrl, err = s.GetPresignedUrl(ctx, key, ttlMinutes)
    if err != nil {
        return "", err
    }
    return presignedUrl, nil
}

func NewS3Service(bucketName, region string) (*S3Service, error) {
	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(region),
		// Keep minimal client logging; do NOT log request bodies to avoid dumping binary payloads
		config.WithClientLogMode(aws.LogRetries),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %v", err)
	}

	client := s3.NewFromConfig(cfg)

	baseUrl := fmt.Sprintf("https://%s.s3.%s.amazonaws.com", bucketName, region)

	return &S3Service{
		client:     client,
		bucketName: bucketName,
		region:     region,
		baseUrl:    baseUrl,
	}, nil
}

// NewS3ServiceFromEnv constructs S3Service using environment variables.
// Required envs: S3_BUCKET_NAME, S3_REGION, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY
// Optional: S3_FOLDER_NAME (returned for convenience)
func NewS3ServiceFromEnv() (*S3Service, string, error) {
	// Load .env if present
	_ = godotenv.Load()

	bucket := strings.TrimSpace(os.Getenv("S3_BUCKET_NAME"))
	region := strings.TrimSpace(os.Getenv("S3_REGION"))
	accessKey := strings.TrimSpace(os.Getenv("S3_ACCESS_KEY_ID"))
	secretKey := strings.TrimSpace(os.Getenv("S3_SECRET_ACCESS_KEY"))
	folder := strings.TrimSpace(os.Getenv("S3_FOLDER_NAME"))

	if bucket == "" || region == "" || accessKey == "" || secretKey == "" {
		return nil, "", fmt.Errorf("missing one or more required S3 envs: S3_BUCKET_NAME, S3_REGION, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY")
	}

	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(region),
		config.WithCredentialsProvider(aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""))),
		// Keep minimal client logging; do NOT log request bodies to avoid dumping binary payloads
		config.WithClientLogMode(aws.LogRetries),
	)
	if err != nil {
		return nil, "", fmt.Errorf("failed to load AWS config: %v", err)
	}

	client := s3.NewFromConfig(cfg)
	baseUrl := fmt.Sprintf("https://%s.s3.%s.amazonaws.com", bucket, region)

	svc := &S3Service{
		client:     client,
		bucketName: bucket,
		region:     region,
		baseUrl:    baseUrl,
	}
	return svc, folder, nil
}

// UploadFile uploads file to S3 and returns presigned URL with TTL
func (s *S3Service) UploadFile(
	ctx context.Context,
	key string,
	fileData []byte,
	mimeType string,
	ttlMinutes int,
) (presignedUrl string, err error) {
	log.Printf(" Uploading to S3: s3://%s/%s (size: %.2f MB)",
		s.bucketName, key, float64(len(fileData))/1024/1024)

	// Upload file
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucketName),
		Key:         aws.String(key),
		Body:        bytes.NewReader(fileData),
		ContentType: aws.String(mimeType),
		Metadata: map[string]string{
			"uploadTime": time.Now().UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to upload to S3: %v", err)
	}

	log.Printf(" File uploaded successfully: %s", key)

	// Generate presigned URL
	presignedUrl, err = s.GetPresignedUrl(ctx, key, ttlMinutes)
	if err != nil {
		return "", err
	}

	return presignedUrl, nil
}

// GetPresignedUrl generates a presigned URL for downloading the file
func (s *S3Service) GetPresignedUrl(
	ctx context.Context,
	key string,
	ttlMinutes int,
) (string, error) {
	presignClient := s3.NewPresignClient(s.client)

	request, err := presignClient.PresignGetObject(
		ctx,
		&s3.GetObjectInput{
			Bucket: aws.String(s.bucketName),
			Key:    aws.String(key),
		},
		func(opts *s3.PresignOptions) {
			opts.Expires = time.Duration(ttlMinutes) * time.Minute
		},
	)

	if err != nil {
		return "", fmt.Errorf("failed to generate presigned URL: %v", err)
	}

	log.Printf(" Presigned URL generated (expires in %d min): %s",
		ttlMinutes, request.URL[:80]+"...")

	return request.URL, nil
}

// DeleteFile deletes a file from S3
func (s *S3Service) DeleteFile(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("failed to delete from S3: %v", err)
	}

	log.Printf(" File deleted from S3: %s", key)
	return nil
}

// Put uploads a file without logging its key or creating a shareable URL.
func (s *S3Service) Put(ctx context.Context, key string, data []byte, mimeType string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucketName),
		Key:         aws.String(key),
		Body:        bytes.NewReader(data),
		ContentType: aws.String(mimeType),
	})
	return err
}

// Link returns a temporary URL for one file. It is signed locally, without a
// request to S3, and is not logged because it grants access.
func (s *S3Service) Link(ctx context.Context, key string, ttl time.Duration) (string, error) {
	link, err := s3.NewPresignClient(s.client).PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucketName),
		Key:    aws.String(key),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return link.URL, nil
}

// Get downloads a file, failing if it is larger than limit bytes.
func (s *S3Service) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucketName), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	data, err := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("file is larger than %d bytes", limit)
	}
	return data, err
}

// DownloadLink requires browsers to download non-image attachments.
func (s *S3Service) DownloadLink(ctx context.Context, key, name string, ttl time.Duration) (string, error) {
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	link, err := s3.NewPresignClient(s.client).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucketName), Key: aws.String(key), ResponseContentDisposition: aws.String(disposition)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return link.URL, nil
}
