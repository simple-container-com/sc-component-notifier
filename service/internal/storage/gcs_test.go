// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

type fakeGCSObjects struct {
	mu          sync.Mutex
	objects     map[string][]byte
	ignoreConds bool
}

func newFakeGCS() *fakeGCSObjects { return &fakeGCSObjects{objects: map[string][]byte{}} }

func (f *fakeGCSObjects) write(_ context.Context, name string, data []byte, ifAbsent bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objects[name]; ok && ifAbsent && !f.ignoreConds {
		return errGCSPrecondition
	}
	f.objects[name] = append([]byte(nil), data...)
	return nil
}

func (f *fakeGCSObjects) read(_ context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.objects[name]
	if !ok {
		return nil, errGCSNotFound
	}
	return d, nil
}

func (f *fakeGCSObjects) list(_ context.Context, prefix string, limit int) ([]StoredObject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []StoredObject
	for k, v := range f.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, StoredObject{Path: k, Size: int64(len(v)), ModifiedAt: time.Now()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeGCSObjects) remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objects[name]; !ok {
		return errGCSNotFound
	}
	delete(f.objects, name)
	return nil
}

func TestGCSStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := &GCSStore{bucket: "b", obj: newFakeGCS()}

	if _, err := s.Get(ctx, "/events/1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing object: want ErrNotFound, got %v", err)
	}
	n, err := s.Put(ctx, "/events/1", strings.NewReader("hello"))
	if err != nil || n != 5 {
		t.Fatalf("put: %d %v", n, err)
	}
	rc, err := s.Get(ctx, "events/1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if string(b) != "hello" {
		t.Fatalf("got %q", b)
	}
	list, err := s.List(ctx, "/events/")
	if err != nil || len(list) != 1 || list[0].Path != "events/1" || list[0].Size != 5 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := s.Delete(ctx, "events/1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "events/1"); err != nil {
		t.Fatalf("delete must be idempotent: %v", err)
	}
	if _, err := s.Presign(ctx, "x", time.Minute); err == nil {
		t.Fatal("presign must fail loudly rather than return an unusable URL")
	}
}

func TestGCSHasObjectsListsOneKey(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"name":"tenant/deliveries/pending/1.json"}],"nextPageToken":"more"}`)
	}))
	defer srv.Close()
	ctx := t.Context()
	client, err := gcs.NewClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	s := &GCSStore{obj: &gcsClientObjects{b: client.Bucket("b")}}

	found, err := s.HasObjects(ctx, "/tenant/deliveries/pending/")
	if !found || err != nil {
		t.Fatalf("HasObjects = %v, %v", found, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 || !strings.HasPrefix(requests[0], "GET /b/b/o?") ||
		!strings.Contains(requests[0], "maxResults=1") ||
		!strings.Contains(requests[0], "prefix=tenant%2Fdeliveries%2Fpending%2F") {
		t.Fatalf("want one prefix LIST with maxResults=1, got %v", requests)
	}
}

func TestGCSStorePutIfAbsentIsExclusive(t *testing.T) {
	run := func(obj gcsObjects) int {
		s := &GCSStore{bucket: "b", obj: obj}
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			wins int
		)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := s.PutIfAbsent(context.Background(), "lease/tick", []byte("x"))
				if err != nil {
					t.Error(err)
				}
				if ok {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		return wins
	}

	if w := run(newFakeGCS()); w != 1 {
		t.Fatalf("want exactly one lease winner, got %d", w)
	}
	broken := newFakeGCS()
	broken.ignoreConds = true
	if w := run(broken); w == 1 {
		t.Fatal("negative control: a backend ignoring ifGenerationMatch=0 must be detected")
	}
}

func TestMapGCSErr(t *testing.T) {
	if !errors.Is(mapGCSErr(gcs.ErrObjectNotExist), errGCSNotFound) {
		t.Fatal("ErrObjectNotExist")
	}
	if !errors.Is(mapGCSErr(&googleapi.Error{Code: 412}), errGCSPrecondition) {
		t.Fatal("412")
	}
	if !errors.Is(mapGCSErr(&googleapi.Error{Code: 404}), errGCSNotFound) {
		t.Fatal("404")
	}
	other := mapGCSErr(&googleapi.Error{Code: 403})
	if errors.Is(other, errGCSNotFound) || errors.Is(other, errGCSPrecondition) {
		t.Fatal("403 must stay a hard error, never read as missing or contended")
	}
}

type countingCloser struct{ n int }

func (c *countingCloser) Close() error { c.n++; return nil }

func TestGCSStoreCloseReleasesTheClient(t *testing.T) {
	c := &countingCloser{}
	s := &GCSStore{bucket: "b", obj: newFakeGCS(), client: c}
	if err := s.Close(); err != nil || c.n != 1 {
		t.Fatalf("close err=%v calls=%d", err, c.n)
	}
	if err := (&GCSStore{}).Close(); err != nil {
		t.Fatalf("a store without a client closes cleanly, got %v", err)
	}
}
