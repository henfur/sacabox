package garage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	// PartSize bounds the memory of one write stream: one buffer, no parallel parts.
	PartSize = 16 << 20
	MaxParts = 10000
	// MaxObjectSize is S3's part-count limit at our part size (156.25 GiB).
	MaxObjectSize = int64(MaxParts) * PartSize
	// Region matches s3_region in the generated Garage config.
	Region = "garage"
)

// Copies above CopyThreshold use multipart UploadPartCopy in CopyPartSize ranges
// (variables so tests can exercise the multipart path with small objects).
var (
	CopyThreshold int64 = 5 << 30
	CopyPartSize  int64 = 1 << 30
)

var (
	ErrNotFound = errors.New("no such object")
	// ErrChanged: an If-Match precondition failed (the object was rewritten).
	ErrChanged  = errors.New("object changed")
	ErrTooLarge = fmt.Errorf("object larger than the maximum of %d bytes", MaxObjectSize)
	// ErrKeyTooLong: Garage's LMDB database refused the key (MDB_BAD_VALSIZE, over 479 bytes in
	// Garage 2.4.1). Garage answers it with a 503, but it is no outage. The key rules keep keys
	// at 400 bytes, so this should never happen.
	ErrKeyTooLong = errors.New("key too long for the file store's database")
)

func isValSize(err error) bool { return err != nil && strings.Contains(err.Error(), "MDB_BAD_VALSIZE") }

// S3 wraps the object operations sacabox-files uses on its buckets.
type S3 struct{ c *s3.Client }

// NewS3 builds a client from a literal config: no environment, profile or IMDS lookup.
func NewS3(socket, accessKey, secret string) *S3 {
	cfg := aws.Config{
		Region:     Region,
		HTTPClient: unixClient(socket),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secret, Source: "sacabox-files"}, nil
		}),
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxBackoff = time.Second
				// a key the database can't hold fails the same way every time: no retry
				o.Retryables = append([]retry.IsErrorRetryable{retry.IsErrorRetryableFunc(func(err error) aws.Ternary {
					if isValSize(err) {
						return aws.FalseTernary
					}
					return aws.UnknownTernary
				})}, o.Retryables...)
			})
		},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	return &S3{c: s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String("http://localhost")
		o.UsePathStyle = true
	})}
}

type Object struct {
	Key      string    `json:"key"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	ETag     string    `json:"-"`
}

func (s *S3) Head(ctx context.Context, bucket, key string) (*Object, error) {
	out, err := s.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, wrap(err)
	}
	return &Object{Key: key, Size: aws.ToInt64(out.ContentLength), Modified: aws.ToTime(out.LastModified), ETag: aws.ToString(out.ETag)}, nil
}

// Get streams an object; with ifMatch set, it fails with ErrChanged if the ETag differs.
func (s *S3) Get(ctx context.Context, bucket, key, ifMatch string) (io.ReadCloser, *Object, error) {
	in := &s3.GetObjectInput{Bucket: &bucket, Key: &key}
	if ifMatch != "" {
		in.IfMatch = &ifMatch
	}
	out, err := s.c.GetObject(ctx, in)
	if err != nil {
		return nil, nil, wrap(err)
	}
	return out.Body, &Object{Key: key, Size: aws.ToInt64(out.ContentLength), Modified: aws.ToTime(out.LastModified), ETag: aws.ToString(out.ETag)}, nil
}

// List returns one page below prefix. With delimit, keys are grouped at the next "/".
// next is an opaque continuation token, empty on the last page.
func (s *S3) List(ctx context.Context, bucket, prefix string, delimit bool, token string, limit int32) (prefixes []string, objs []Object, next string, err error) {
	in := &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &prefix, MaxKeys: &limit}
	if delimit {
		in.Delimiter = aws.String("/")
	}
	if token != "" {
		in.ContinuationToken = &token
	}
	out, err := s.c.ListObjectsV2(ctx, in)
	if err != nil {
		return nil, nil, "", wrap(err)
	}
	for _, p := range out.CommonPrefixes {
		prefixes = append(prefixes, aws.ToString(p.Prefix))
	}
	for _, o := range out.Contents {
		objs = append(objs, Object{Key: aws.ToString(o.Key), Size: aws.ToInt64(o.Size), Modified: aws.ToTime(o.LastModified), ETag: aws.ToString(o.ETag)})
	}
	if aws.ToBool(out.IsTruncated) {
		next = aws.ToString(out.NextContinuationToken)
	}
	return prefixes, objs, next, nil
}

// Walk calls fn for every object below prefix, in key order.
func (s *S3) Walk(ctx context.Context, bucket, prefix string, fn func(Object) error) error {
	token := ""
	for {
		_, objs, next, err := s.List(ctx, bucket, prefix, false, token, 1000)
		if err != nil {
			return err
		}
		for _, o := range objs {
			if err := fn(o); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		token = next
	}
}

// Put streams r into bucket/key and returns the bytes written. Up to PartSize it sends one
// PutObject; beyond, a multipart upload of sequential PartSize parts, aborted on any error,
// so a failed write never leaves an object or an incomplete upload behind.
func (s *S3) Put(ctx context.Context, bucket, key string, r io.Reader) (int64, error) {
	buf := make([]byte, PartSize)
	n, err := io.ReadFull(r, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return 0, err
	}
	if err != nil {
		_, perr := s.c.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &key,
			Body: bytes.NewReader(buf[:n]), ContentLength: aws.Int64(int64(n))})
		if perr != nil {
			return 0, wrap(perr)
		}
		return int64(n), nil
	}
	mp, err := s.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return 0, wrap(err)
	}
	total, err := s.uploadParts(ctx, bucket, key, mp.UploadId, buf, n, r)
	if err != nil {
		s.abort(bucket, key, mp.UploadId)
		return 0, err
	}
	return total, nil
}

func (s *S3) uploadParts(ctx context.Context, bucket, key string, id *string, buf []byte, n int, r io.Reader) (int64, error) {
	var parts []types.CompletedPart
	var total int64
	for num := int32(1); ; num++ {
		if num > MaxParts {
			return 0, ErrTooLarge
		}
		out, err := s.c.UploadPart(ctx, &s3.UploadPartInput{Bucket: &bucket, Key: &key, UploadId: id,
			PartNumber: aws.Int32(num), Body: bytes.NewReader(buf[:n]), ContentLength: aws.Int64(int64(n))})
		if err != nil {
			return 0, wrap(err)
		}
		parts = append(parts, types.CompletedPart{ETag: out.ETag, PartNumber: aws.Int32(num)})
		total += int64(n)
		var rerr error
		// after a short read the next ReadFull returns io.EOF
		if n, rerr = io.ReadFull(r, buf); rerr == io.EOF {
			break
		} else if rerr != nil && rerr != io.ErrUnexpectedEOF {
			return 0, rerr
		}
	}
	_, err := s.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &bucket, Key: &key,
		UploadId: id, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		return 0, wrap(err)
	}
	return total, nil
}

// abort runs even when ctx was cancelled: the incomplete upload must not stay behind.
func (s *S3) abort(bucket, key string, id *string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = s.c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &bucket, Key: &key, UploadId: id})
}

func copySource(bucket, key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return bucket + "/" + strings.Join(parts, "/")
}

// Copy copies an object server-side: one CopyObject up to CopyThreshold, above it a multipart
// upload of UploadPartCopy ranges, aborted on any error.
func (s *S3) Copy(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, size int64) error {
	src := copySource(srcBucket, srcKey)
	if size <= CopyThreshold {
		_, err := s.c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: &dstBucket, Key: &dstKey, CopySource: &src})
		return wrap(err)
	}
	mp, err := s.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &dstBucket, Key: &dstKey})
	if err != nil {
		return wrap(err)
	}
	var parts []types.CompletedPart
	for num, off := int32(1), int64(0); off < size; num, off = num+1, off+CopyPartSize {
		end := min(off+CopyPartSize, size) - 1
		out, err := s.c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: &dstBucket, Key: &dstKey,
			UploadId: mp.UploadId, PartNumber: aws.Int32(num), CopySource: &src,
			CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", off, end))})
		if err != nil {
			s.abort(dstBucket, dstKey, mp.UploadId)
			return wrap(err)
		}
		parts = append(parts, types.CompletedPart{ETag: out.CopyPartResult.ETag, PartNumber: aws.Int32(num)})
	}
	_, err = s.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &dstBucket, Key: &dstKey,
		UploadId: mp.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		s.abort(dstBucket, dstKey, mp.UploadId)
		return wrap(err)
	}
	return nil
}

func (s *S3) Delete(ctx context.Context, bucket, key string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key})
	return wrap(err)
}

// DeleteMany deletes up to 1000 keys in one request.
func (s *S3) DeleteMany(ctx context.Context, bucket string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	ids := make([]types.ObjectIdentifier, len(keys))
	for i := range keys {
		ids[i] = types.ObjectIdentifier{Key: &keys[i]}
	}
	out, err := s.c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &bucket,
		Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)}})
	if err != nil {
		return wrap(err)
	}
	if len(out.Errors) > 0 {
		e := out.Errors[0]
		return &S3Error{Code: aws.ToString(e.Code), Err: fmt.Errorf("delete %d objects failed, first: %s", len(out.Errors), aws.ToString(e.Message))}
	}
	return nil
}

// AbortUploads aborts every incomplete multipart upload in bucket and returns how many.
func (s *S3) AbortUploads(ctx context.Context, bucket string) (int, error) {
	n := 0
	var keyMarker, idMarker *string
	for {
		out, err := s.c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &bucket,
			KeyMarker: keyMarker, UploadIdMarker: idMarker})
		if err != nil {
			return n, wrap(err)
		}
		for _, u := range out.Uploads {
			if _, err := s.c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &bucket,
				Key: u.Key, UploadId: u.UploadId}); err != nil {
				return n, wrap(err)
			}
			n++
		}
		if !aws.ToBool(out.IsTruncated) {
			return n, nil
		}
		keyMarker, idMarker = out.NextKeyMarker, out.NextUploadIdMarker
	}
}

// S3Error keeps the S3 error code of a failed call; the full error goes to the journal only.
type S3Error struct {
	Code   string
	Status int
	Err    error
}

func (e *S3Error) Error() string { return e.Err.Error() }
func (e *S3Error) Unwrap() error { return e.Err }

func wrap(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		// no S3 answer at all: refused or broken connection to the socket
		return &Unavailable{Err: err}
	}
	status := 0
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) {
		status = re.HTTPStatusCode()
	}
	code := ae.ErrorCode()
	switch {
	case isValSize(err):
		return fmt.Errorf("%w: %w", ErrKeyTooLong, &S3Error{Code: code, Status: status, Err: err})
	case code == "NoSuchKey" || code == "NotFound" || (status == http.StatusNotFound && code != "NoSuchBucket"):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case code == "PreconditionFailed" || status == http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %w", ErrChanged, err)
	case code == "ServiceUnavailable" || code == "SlowDown" || status == http.StatusServiceUnavailable:
		return &Unavailable{Err: &S3Error{Code: code, Status: status, Err: err}}
	}
	return &S3Error{Code: code, Status: status, Err: err}
}

// IsQuota reports whether err is Garage refusing a write because a bucket quota
// (max_size, max_objects) is reached: the backstop, never the normal refusal path.
func IsQuota(err error) bool {
	var e *S3Error
	return errors.As(err, &e) && e.Status == http.StatusForbidden && strings.Contains(strings.ToLower(e.Err.Error()), "quota")
}
