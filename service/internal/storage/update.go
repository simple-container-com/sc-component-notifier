// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// ObjectUpdater applies an update only if the object is still the one read.
// A nil replacement, missing object, or concurrent change returns false.
type ObjectUpdater interface {
	UpdateObject(ctx context.Context, path string, update func([]byte) ([]byte, error)) (bool, error)
}

func (s *S3Store) UpdateObject(ctx context.Context, path string, update func([]byte) ([]byte, error)) (bool, error) {
	path = strings.TrimPrefix(path, "/")
	bucket, key := aws.String(s.cfg.Bucket), aws.String(path)
	obj, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
	if err != nil {
		var missing *types.NoSuchKey
		if errors.As(err, &missing) {
			return false, nil
		}
		return false, err
	}
	defer obj.Body.Close()
	body, err := io.ReadAll(obj.Body)
	if err != nil {
		return false, err
	}
	next, err := update(body)
	if err != nil || next == nil {
		return false, err
	}
	if aws.ToString(obj.ETag) == "" {
		return false, errors.New("object has no ETag")
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: bucket, Key: key, IfMatch: obj.ETag, Body: bytes.NewReader(next),
	})
	if isPreconditionFailed(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *MongoStore) UpdateObject(ctx context.Context, path string, update func([]byte) ([]byte, error)) (bool, error) {
	path = strings.TrimPrefix(path, "/")
	coll := s.collectionFor(path)
	var doc MongoDoc
	if err := coll.FindOne(ctx, bson.M{"_id": path}).Decode(&doc); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		return false, err
	}
	next, err := update(doc.Body.Data)
	if err != nil || next == nil {
		return false, err
	}
	previous := doc.Body
	doc.Body = primitive.Binary{Data: next}
	doc.UpdatedAt = time.Now().UTC()
	result, err := coll.ReplaceOne(ctx, bson.M{"_id": path, "body": previous}, doc)
	return err == nil && result.MatchedCount != 0, err
}

func (s *FSStore) UpdateObject(ctx context.Context, path string, update func([]byte) ([]byte, error)) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	full, err := s.resolveKey(path)
	if err != nil {
		return false, err
	}
	body, err := os.ReadFile(full)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	next, err := update(body)
	if err != nil || next == nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err = s.put(path, bytes.NewReader(next))
	return err == nil, err
}

func (s *InMemoryStore) UpdateObject(ctx context.Context, path string, update func([]byte) ([]byte, error)) (bool, error) {
	path = strings.TrimPrefix(path, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok := s.objects[path]
	if !ok {
		return false, nil
	}
	next, err := update(bytes.Clone(obj.body))
	if err != nil || next == nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.objects[path] = memObject{body: next, modifiedAt: time.Now().UTC()}
	return true, nil
}
