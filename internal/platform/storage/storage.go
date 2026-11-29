package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"time"

	"github.com/disintegration/imaging"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var ErrNotConfigured = errors.New("object storage is not configured")

type Store struct {
	client    *minio.Client
	bucket    string
	publicURL string
}

type Settings struct {
	Endpoint, Region, Bucket, AccessKey, SecretKey, PublicURL string
	UseSSL                                                    bool
}

func New(s Settings) (*Store, error) {
	if s.Endpoint == "" || s.Bucket == "" {
		return &Store{}, nil
	}
	client, err := minio.New(s.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(s.AccessKey, s.SecretKey, ""),
		Secure: s.UseSSL,
		Region: s.Region,
	})
	if err != nil {
		return nil, err
	}
	return &Store{client: client, bucket: s.Bucket, publicURL: s.PublicURL}, nil
}

func (s *Store) Enabled() bool { return s.client != nil }

type Uploaded struct {
	PublicURL string
	Key       string
}

const maxDimension = 1600

// UploadDocument re-encodes an image as a bounded JPEG and stores it under the driver's prefix.
func (s *Store) UploadDocument(ctx context.Context, data []byte, driverID, documentType string) (*Uploaded, error) {
	if !s.Enabled() {
		return nil, ErrNotConfigured
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("unsupported image: %w", err)
	}
	if b := img.Bounds(); b.Dx() > maxDimension || b.Dy() > maxDimension {
		img = imaging.Fit(img, maxDimension, maxDimension, imaging.Lanczos)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}

	key := fmt.Sprintf("drivers/%s/%s-%s-%d.jpg", driverID, documentType, uuid.NewString()[:8], time.Now().Unix())
	_, err = s.client.PutObject(ctx, s.bucket, key, &buf, int64(buf.Len()), minio.PutObjectOptions{ContentType: "image/jpeg"})
	if err != nil {
		return nil, err
	}
	return &Uploaded{PublicURL: s.publicURL + "/" + key, Key: key}, nil
}
