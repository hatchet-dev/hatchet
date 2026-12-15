package v2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ObjectStore is where the exporter writes a sealed chunk and the cold reader reads it back by
// byte range (06-offload.md). One object per chunk; the key is the schema's convention,
// chunks/p{partition}/c{chunk}.hcl, below the store's prefix.
type ObjectStore interface {
	// Put writes the whole object from body, overwriting an existing one; it returns the bytes written.
	Put(ctx context.Context, key string, body io.Reader) (int64, error)
	// GetRange reads length bytes from offset.
	GetRange(ctx context.Context, key string, offset, length int64) ([]byte, error)
	// GetSuffix reads the last length bytes (the whole object when it is shorter).
	GetSuffix(ctx context.Context, key string, length int64) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// ErrObjectNotFound is what a read of a deleted object returns, whatever the store.
var ErrObjectNotFound = errors.New("object not found")

// ChunkObjectKey is the object key of a chunk: derived from the id and the block size, so a retried
// export overwrites the same object (v2_stream_chunk.object_key), and two exporters that cut blocks
// differently (a rolling change of the block size) write two objects, each marked with its own block
// index; readers take the key from the row.
func ChunkObjectKey(chunkID int64, blockSize int) string {
	return fmt.Sprintf("chunks/p%d/c%d.b%d.hcl", chunkPartition(chunkID), chunkID, blockSize)
}

// S3ObjectStoreConfig is the v1 payload store's S3 configuration (cloud's S3ExternalStoreConfig):
// a deployment that offloads v1 payloads passes the same bucket and credentials.
type S3ObjectStoreConfig struct {
	Bucket          string
	Region          string
	Prefix          string
	EndpointURL     string
	AccessKeyID     string
	SecretAccessKey string
	PathStyle       bool
}

// s3PartSize is the multipart upload's first part size; the exporter's memory per upload is one
// part. The part size doubles every s3PartsPerSize parts up to s3MaxPartSize, so an object of up
// to ~8 TiB stays under S3's 10,000-part limit (16 MiB parts alone would cap an object at 156 GiB).
const (
	s3PartSize     = 16 << 20
	s3MaxPartSize  = 4 << 30
	s3PartsPerSize = 1000
)

type s3ObjectStore struct {
	client *s3.Client
	bucket string
	prefix string
}

// NewS3ObjectStore builds the store as cloud's NewS3ExternalStore builds the v1 payload store's
// client: static credentials when given, else the default chain; an explicit endpoint for
// S3-compatible stores; path style for them.
func NewS3ObjectStore(ctx context.Context, cfg S3ObjectStoreConfig) (ObjectStore, error) {
	if cfg.Bucket == "" || cfg.Region == "" {
		return nil, fmt.Errorf("the v2 object store needs a bucket and a region")
	}

	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region)}

	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)

	if err != nil {
		return nil, fmt.Errorf("could not load the AWS configuration: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.PathStyle
		// ranged GETs carry no checksum; the SDK would log that on every one
		o.DisableLogOutputChecksumValidationSkipped = true

		if cfg.EndpointURL != "" {
			o.BaseEndpoint = aws.String(cfg.EndpointURL)
		}
	})

	return &s3ObjectStore{client: client, bucket: cfg.Bucket, prefix: normalizePrefix(cfg.Prefix)}, nil
}

func normalizePrefix(p string) string {
	p = strings.Trim(p, "/")

	if p == "" {
		return ""
	}

	return p + "/"
}

func (s *s3ObjectStore) Put(ctx context.Context, key string, body io.Reader) (int64, error) {
	key = s.prefix + key
	part := make([]byte, s3PartSize)
	n, err := io.ReadFull(body, part)

	// the whole object fits in one part: a plain PUT
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		_, err := s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, Body: bytes.NewReader(part[:n]), ContentLength: aws.Int64(int64(n))})

		return int64(n), err
	}

	if err != nil {
		return 0, err
	}

	created, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &s.bucket, Key: &key})

	if err != nil {
		return 0, err
	}

	var (
		parts []types.CompletedPart
		total int64
	)

	for {
		num := int32(len(parts) + 1) // nolint:gosec

		up, err := s.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: &s.bucket, Key: &key, UploadId: created.UploadId, PartNumber: aws.Int32(num), Body: bytes.NewReader(part[:n]), ContentLength: aws.Int64(int64(n))})

		if err != nil {
			s.abort(key, created.UploadId)
			return 0, err
		}

		parts = append(parts, types.CompletedPart{ETag: up.ETag, PartNumber: aws.Int32(num)})
		total += int64(n)

		if len(parts)%s3PartsPerSize == 0 && len(part) < s3MaxPartSize {
			part = make([]byte, 2*len(part))
		}

		n, err = io.ReadFull(body, part)

		if err == io.EOF || (err == io.ErrUnexpectedEOF && n == 0) {
			break
		}

		if err != nil && err != io.ErrUnexpectedEOF {
			s.abort(key, created.UploadId)
			return 0, err
		}

		// a short read is the last part: uploaded by the next turn of the loop, which then sees EOF
		if err == io.ErrUnexpectedEOF {
			body = bytes.NewReader(nil)
		}
	}

	_, err = s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &s.bucket, Key: &key, UploadId: created.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})

	if err != nil {
		s.abort(key, created.UploadId)
		return 0, err
	}

	return total, nil
}

// abort releases the parts of a failed upload; best effort (a bucket rule bounds what is left).
func (s *s3ObjectStore) abort(key string, uploadID *string) {
	_, _ = s.client.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: &key, UploadId: uploadID})
}

func (s *s3ObjectStore) GetRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	return s.get(ctx, key, fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
}

func (s *s3ObjectStore) GetSuffix(ctx context.Context, key string, length int64) ([]byte, error) {
	return s.get(ctx, key, fmt.Sprintf("bytes=-%d", length))
}

func (s *s3ObjectStore) get(ctx context.Context, key, rng string) ([]byte, error) {
	key = s.prefix + key
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key, Range: &rng})

	if err != nil {
		var noKey *types.NoSuchKey

		if errors.As(err, &noKey) {
			return nil, ErrObjectNotFound
		}

		return nil, err
	}

	defer out.Body.Close()

	return io.ReadAll(out.Body)
}

func (s *s3ObjectStore) Delete(ctx context.Context, key string) error {
	key = s.prefix + key
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})

	return err
}

// fsObjectStore keeps the objects in a directory: local runs and the e2e.
type fsObjectStore struct {
	dir string
}

func NewFSObjectStore(dir string) (ObjectStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("the v2 object store needs a directory")
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	return &fsObjectStore{dir: dir}, nil
}

func (f *fsObjectStore) path(key string) string {
	return filepath.Join(f.dir, filepath.FromSlash(key))
}

func (f *fsObjectStore) Put(ctx context.Context, key string, body io.Reader) (int64, error) {
	path := f.path(key)

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".put-*")

	if err != nil {
		return 0, err
	}

	n, err := io.Copy(tmp, body)

	if cerr := tmp.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}

	if err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}

	return n, nil
}

func (f *fsObjectStore) GetRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	file, err := f.open(key)

	if err != nil {
		return nil, err
	}

	defer file.Close()

	buf := make([]byte, length)
	n, err := file.ReadAt(buf, offset)

	if err != nil && err != io.EOF {
		return nil, err
	}

	return buf[:n], nil
}

func (f *fsObjectStore) GetSuffix(ctx context.Context, key string, length int64) ([]byte, error) {
	file, err := f.open(key)

	if err != nil {
		return nil, err
	}

	defer file.Close()

	info, err := file.Stat()

	if err != nil {
		return nil, err
	}

	offset := max(info.Size()-length, 0)
	buf := make([]byte, info.Size()-offset)
	n, err := file.ReadAt(buf, offset)

	if err != nil && err != io.EOF {
		return nil, err
	}

	return buf[:n], nil
}

func (f *fsObjectStore) open(key string) (*os.File, error) {
	file, err := os.Open(f.path(key))

	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrObjectNotFound
	}

	return file, err
}

func (f *fsObjectStore) Delete(ctx context.Context, key string) error {
	err := os.Remove(f.path(key))

	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	return err
}
