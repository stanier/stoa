// Package artifacts resolves the signed attachment IDs that webd hands out
// for uploads stored in S3-compatible object storage (Garage).
//
// An ID is hex(hmac_sha256(secret, key)[:8]) + "." + base64url(key). Anyone
// holding the shared ATTACHMENT_SECRET can check an ID and fetch the object;
// no database is involved.
package artifacts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// ErrMalformedID and ErrBadSignature are returned by ParseID.
var (
	ErrMalformedID  = errors.New("malformed attachment ID")
	ErrBadSignature = errors.New("attachment ID signature mismatch")
)

// MakeID returns the signed ID for an object key.
func MakeID(secret []byte, key string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(key))
	return hex.EncodeToString(mac.Sum(nil)[:8]) + "." + base64.RawURLEncoding.EncodeToString([]byte(key))
}

// ParseID checks an ID's signature and returns the object key it names.
func ParseID(secret []byte, id string) (string, error) {
	sig, enc, ok := strings.Cut(id, ".")
	if !ok || len(sig) != 16 {
		return "", ErrMalformedID
	}
	want, err := hex.DecodeString(sig)
	if err != nil {
		return "", ErrMalformedID
	}
	key, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil || len(key) == 0 {
		return "", ErrMalformedID
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(key)
	if !hmac.Equal(want, mac.Sum(nil)[:8]) {
		return "", ErrBadSignature
	}
	return string(key), nil
}

// Config is what a Store needs to reach the bucket.
type Config struct {
	Secret          []byte
	Endpoint        string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
}

// ConfigFromEnv reads a Config from ATTACHMENT_SECRET and <prefix>S3_ENDPOINT,
// <prefix>S3_REGION, <prefix>S3_BUCKET, <prefix>S3_ACCESS_KEY_ID and
// <prefix>S3_SECRET_ACCESS_KEY. ok is false when no endpoint is set.
func ConfigFromEnv(prefix string) (cfg Config, ok bool, err error) {
	endpoint := os.Getenv(prefix + "S3_ENDPOINT")
	if endpoint == "" {
		return Config{}, false, nil
	}
	cfg = Config{
		Secret:          []byte(os.Getenv("ATTACHMENT_SECRET")),
		Endpoint:        strings.TrimRight(endpoint, "/"),
		Region:          os.Getenv(prefix + "S3_REGION"),
		Bucket:          os.Getenv(prefix + "S3_BUCKET"),
		AccessKeyID:     os.Getenv(prefix + "S3_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv(prefix + "S3_SECRET_ACCESS_KEY"),
	}
	if cfg.Bucket == "" {
		cfg.Bucket = "uploads"
	}
	if len(cfg.Secret) == 0 {
		return cfg, true, fmt.Errorf("artifacts: ATTACHMENT_SECRET is required when %sS3_ENDPOINT is set", prefix)
	}
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return cfg, true, fmt.Errorf("artifacts: %sS3_ACCESS_KEY_ID and %sS3_SECRET_ACCESS_KEY are required", prefix, prefix)
	}
	return cfg, true, nil
}

// objectAPI is the part of the S3 client a Store uses (a seam for tests).
type objectAPI interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

// Store fetches and deletes uploads by attachment ID.
type Store struct {
	secret []byte
	bucket string
	api    objectAPI
}

// New builds a Store. Path-style addressing is forced, as Garage needs it.
func New(cfg Config) (*Store, error) {
	if len(cfg.Secret) == 0 {
		return nil, errors.New("artifacts: secret is required")
	}
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("artifacts: endpoint and bucket are required")
	}
	region := cfg.Region
	if region == "" {
		region = "garage"
	}
	client := s3.NewFromConfig(aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
	}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(cfg.Endpoint)
		o.UsePathStyle = true
	})
	return &Store{secret: cfg.Secret, bucket: cfg.Bucket, api: client}, nil
}

// ErrTooLarge is returned by Get when an object exceeds the caller's limit.
var ErrTooLarge = errors.New("attachment too large")

// Get returns the bytes of the upload id names, up to max bytes.
func (s *Store) Get(ctx context.Context, id string, max int64) ([]byte, error) {
	key, err := ParseID(s.secret, id)
	if err != nil {
		return nil, err
	}
	out, err := s.api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("artifacts: get: %w", err)
	}
	defer out.Body.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, io.LimitReader(out.Body, max+1)); err != nil {
		return nil, fmt.Errorf("artifacts: read: %w", err)
	}
	if int64(buf.Len()) > max {
		return nil, ErrTooLarge
	}
	return buf.Bytes(), nil
}

// Delete removes the upload id names.
func (s *Store) Delete(ctx context.Context, id string) error {
	key, err := ParseID(s.secret, id)
	if err != nil {
		return err
	}
	if _, err := s.api.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}); err != nil {
		return fmt.Errorf("artifacts: delete: %w", err)
	}
	return nil
}

// DataURI returns data as a data: URI with the given MIME type.
func DataURI(mime string, data []byte) string {
	if mime == "" {
		mime = "application/octet-stream"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}
