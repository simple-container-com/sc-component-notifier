// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

// gcsObjects is the object surface GCSStore needs; production wraps the
// Cloud Storage client, tests use an in-memory fake.
type gcsObjects interface {
	write(ctx context.Context, name string, data []byte, ifAbsent bool) error
	read(ctx context.Context, name string) ([]byte, error)
	list(ctx context.Context, prefix string, limit int) ([]StoredObject, error)
	remove(ctx context.Context, name string) error
}

var (
	errGCSNotFound     = errors.New("gcs: object not found")
	errGCSPrecondition = errors.New("gcs: precondition failed")
)

// GCSStore is the Store on Google Cloud Storage, authenticated with
// Application Default Credentials (the Cloud Run service account).
type GCSStore struct {
	bucket string
	obj    gcsObjects
	client io.Closer
}

// NewGCSStore builds a GCSStore on the default Cloud Storage client.
func NewGCSStore(ctx context.Context, bucket string) (*GCSStore, error) {
	if bucket == "" {
		return nil, errors.New("gcs: bucket is required")
	}
	c, err := gcs.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs: new client: %w", err)
	}
	return &GCSStore{bucket: bucket, obj: &gcsClientObjects{b: c.Bucket(bucket)}, client: c}, nil
}

// Close releases the Cloud Storage client.
func (s *GCSStore) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

func (s *GCSStore) Put(ctx context.Context, path string, body io.Reader) (int64, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return 0, fmt.Errorf("gcs put %q: read body: %w", path, err)
	}
	if err := s.obj.write(ctx, strings.TrimPrefix(path, "/"), data, false); err != nil {
		return 0, fmt.Errorf("gcs put %q: %w", path, err)
	}
	return int64(len(data)), nil
}

func (s *GCSStore) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	data, err := s.obj.read(ctx, strings.TrimPrefix(path, "/"))
	if errors.Is(err, errGCSNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("gcs get %q: %w", path, err)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s *GCSStore) List(ctx context.Context, prefix string) ([]StoredObject, error) {
	return s.list(ctx, prefix, 0)
}

func (s *GCSStore) HasObjects(ctx context.Context, prefix string) (bool, error) {
	out, err := s.list(ctx, prefix, 1)
	return len(out) != 0, err
}

func (s *GCSStore) list(ctx context.Context, prefix string, limit int) ([]StoredObject, error) {
	out, err := s.obj.list(ctx, strings.TrimPrefix(prefix, "/"), limit)
	if err != nil {
		return nil, fmt.Errorf("gcs list %q: %w", prefix, err)
	}
	return out, nil
}

// Delete is idempotent, matching S3Store (S3 DeleteObject succeeds on a
// missing key).
func (s *GCSStore) Delete(ctx context.Context, path string) error {
	err := s.obj.remove(ctx, strings.TrimPrefix(path, "/"))
	if err != nil && !errors.Is(err, errGCSNotFound) {
		return fmt.Errorf("gcs delete %q: %w", path, err)
	}
	return nil
}

// Presign is not offered: signing a GCS URL from ADC on Cloud Run needs
// iam.serviceAccounts.signBlob, which the notifier is not granted.
func (s *GCSStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "", errors.New("gcs: presigned URLs are not supported by this build")
}

// PutIfAbsent implements ConditionalPutter with ifGenerationMatch=0, so
// two overlapping drains cannot both take the tick lease.
func (s *GCSStore) PutIfAbsent(ctx context.Context, path string, body []byte) (bool, error) {
	err := s.obj.write(ctx, strings.TrimPrefix(path, "/"), body, true)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errGCSPrecondition):
		return false, nil
	default:
		return false, fmt.Errorf("gcs conditional put %q: %w", path, err)
	}
}

func (s *GCSStore) UpdateObject(ctx context.Context, path string, update func([]byte) ([]byte, error)) (bool, error) {
	client, ok := s.obj.(*gcsClientObjects)
	if !ok {
		return false, errors.New("gcs object updates are unavailable")
	}
	obj := client.b.Object(strings.TrimPrefix(path, "/"))
	r, err := obj.NewReader(ctx)
	if errors.Is(mapGCSErr(err), errGCSNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		return false, err
	}
	next, err := update(body)
	if err != nil || next == nil {
		return false, err
	}
	w := obj.If(gcs.Conditions{GenerationMatch: r.Attrs.Generation}).NewWriter(ctx)
	w.ChunkSize = 0
	if _, err := w.Write(next); err != nil {
		_ = w.Close()
		return false, err
	}
	err = mapGCSErr(w.Close())
	if errors.Is(err, errGCSPrecondition) || errors.Is(err, errGCSNotFound) {
		return false, nil
	}
	return err == nil, err
}

type gcsClientObjects struct {
	b *gcs.BucketHandle
}

func mapGCSErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return fmt.Errorf("%w: %w", errGCSNotFound, err)
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		switch ge.Code {
		case 404:
			return fmt.Errorf("%w: %w", errGCSNotFound, err)
		case 412:
			return fmt.Errorf("%w: %w", errGCSPrecondition, err)
		}
	}
	return err
}

func (c *gcsClientObjects) write(ctx context.Context, name string, data []byte, ifAbsent bool) error {
	o := c.b.Object(name)
	if ifAbsent {
		o = o.If(gcs.Conditions{DoesNotExist: true})
	}
	w := o.NewWriter(ctx)
	w.ChunkSize = 0
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return mapGCSErr(err)
	}
	return mapGCSErr(w.Close())
}

func (c *gcsClientObjects) read(ctx context.Context, name string) ([]byte, error) {
	r, err := c.b.Object(name).NewReader(ctx)
	if err != nil {
		return nil, mapGCSErr(err)
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(r)
	return data, mapGCSErr(err)
}

func (c *gcsClientObjects) list(ctx context.Context, prefix string, limit int) ([]StoredObject, error) {
	it := c.b.Objects(ctx, &gcs.Query{Prefix: prefix})
	it.PageInfo().MaxSize = limit
	var out []StoredObject
	for limit == 0 || len(out) < limit {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, mapGCSErr(err)
		}
		out = append(out, StoredObject{Path: a.Name, Size: a.Size, ModifiedAt: a.Updated})
	}
	return out, nil
}

func (c *gcsClientObjects) remove(ctx context.Context, name string) error {
	return mapGCSErr(c.b.Object(name).Delete(ctx))
}
