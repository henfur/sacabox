package garage

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// LeaveIncompleteUpload simulates a crash in the middle of a multipart upload.
func LeaveIncompleteUpload(ctx context.Context, s *S3, bucket, key string) error {
	_, err := s.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &bucket, Key: &key})
	return err
}
